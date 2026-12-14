package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"transaction-service/internal/domain"
)

// TransactionCursor identifies a keyset pagination position in account entry history.
type TransactionCursor struct {
	CreatedAt time.Time
	EntryID   string
}

// ListAccountTransactionsParams holds parameters for paginated account history lookup.
type ListAccountTransactionsParams struct {
	UserID    string
	AccountID string
	Limit     int
	Cursor    *TransactionCursor
}

const maxNonClosedAccountsPerUser = 10

func (r *PostgresRepo) CreateAccount(ctx context.Context, userID string, currency domain.Currency) (*domain.Account, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create account tx: %w", mapPgError(err))
	}

	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbCleanupTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	// Lock the user row to serialize concurrent account creations for the same user (prevents TOCTOU on the 10-account limit).
	var lockedUserID string
	err = tx.QueryRow(ctx, `
		SELECT id
		FROM users
		WHERE id = $1
		FOR UPDATE
	`, userID).Scan(&lockedUserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrUserNotFound
		}
		return nil, fmt.Errorf("lock user for account creation: %w", mapPgError(err))
	}

	var nonClosedCount int
	err = tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM accounts
		WHERE owner_id = $1
		  AND type = $2
		  AND status <> $3
	`, userID, domain.AccountTypeUser, domain.AccountStatusClosed).Scan(&nonClosedCount)
	if err != nil {
		return nil, fmt.Errorf("count user accounts: %w", mapPgError(err))
	}
	if nonClosedCount >= maxNonClosedAccountsPerUser {
		return nil, domain.ErrAccountLimitReached
	}

	var acc domain.Account
	err = tx.QueryRow(ctx, `
		INSERT INTO accounts (owner_id, currency, balance, type, system_code, status)
		VALUES ($1, $2, 0, $3, NULL, $4)
		RETURNING id, owner_id, currency, balance, type, system_code, status, created_at
	`, userID, currency, domain.AccountTypeUser, domain.AccountStatusActive).Scan(
		&acc.ID,
		&acc.OwnerID,
		&acc.Currency,
		&acc.Balance,
		&acc.Type,
		&acc.SystemCode,
		&acc.Status,
		&acc.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert account: %w", mapPgError(err))
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create account tx: %w", mapPgError(err))
	}

	return &acc, nil
}

func (r *PostgresRepo) ListUserAccounts(ctx context.Context, userID string) ([]domain.Account, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, owner_id, currency, balance, type, system_code, status, created_at
		FROM accounts
		WHERE owner_id = $1 AND type = $2
		ORDER BY created_at ASC, id ASC
	`, userID, domain.AccountTypeUser)
	if err != nil {
		return nil, fmt.Errorf("list user accounts: %w", mapPgError(err))
	}
	defer rows.Close()

	accounts := make([]domain.Account, 0)
	for rows.Next() {
		var acc domain.Account
		if err := rows.Scan(
			&acc.ID,
			&acc.OwnerID,
			&acc.Currency,
			&acc.Balance,
			&acc.Type,
			&acc.SystemCode,
			&acc.Status,
			&acc.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan account: %w", err)
		}
		accounts = append(accounts, acc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate accounts: %w", mapPgError(err))
	}

	return accounts, nil
}

func (r *PostgresRepo) ListAccountTransactions(ctx context.Context, params ListAccountTransactionsParams) ([]domain.AccountTransaction, bool, error) {
	var (
		ownerID *string
		accType domain.AccountType
	)
	err := r.pool.QueryRow(ctx, `
		SELECT owner_id, type
		FROM accounts
		WHERE id = $1
	`, params.AccountID).Scan(&ownerID, &accType)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, domain.ErrAccountNotFound
		}
		return nil, false, fmt.Errorf("check account ownership: %w", mapPgError(err))
	}
	if accType != domain.AccountTypeUser || ownerID == nil || *ownerID != params.UserID {
		return nil, false, domain.ErrForbidden
	}

	fetchLimit := params.Limit + 1
	var rows pgx.Rows
	if params.Cursor == nil {
		rows, err = r.pool.Query(ctx, `
			SELECT e.id, e.transaction_id, t.type, t.status, e.amount, t.description, e.created_at
			FROM entries e
			JOIN transactions t ON t.id = e.transaction_id
			WHERE e.account_id = $1
			ORDER BY e.created_at DESC, e.id DESC
			LIMIT $2
		`, params.AccountID, fetchLimit)
	} else {
		rows, err = r.pool.Query(ctx, `
			SELECT e.id, e.transaction_id, t.type, t.status, e.amount, t.description, e.created_at
			FROM entries e
			JOIN transactions t ON t.id = e.transaction_id
			WHERE e.account_id = $1
			  AND (e.created_at, e.id) < ($2, $3)
			ORDER BY e.created_at DESC, e.id DESC
			LIMIT $4
		`, params.AccountID, params.Cursor.CreatedAt, params.Cursor.EntryID, fetchLimit)
	}
	if err != nil {
		return nil, false, fmt.Errorf("list account transactions: %w", mapPgError(err))
	}
	defer rows.Close()

	items := make([]domain.AccountTransaction, 0, params.Limit)
	for rows.Next() {
		var item domain.AccountTransaction
		if err := rows.Scan(
			&item.EntryID,
			&item.TransactionID,
			&item.Type,
			&item.Status,
			&item.Amount,
			&item.Description,
			&item.CreatedAt,
		); err != nil {
			return nil, false, fmt.Errorf("scan account transaction: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate account transactions: %w", mapPgError(err))
	}

	hasMore := false
	if len(items) > params.Limit {
		hasMore = true
		items = items[:params.Limit]
	}

	return items, hasMore, nil
}
