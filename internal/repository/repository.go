package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"transaction-service/internal/domain"
)

const dbCleanupTimeout = 3 * time.Second

// TransferParams contains validated data required to execute a transfer in the storage layer.
type TransferParams struct {
	UserID         string
	FromAccountID  string
	ToAccountID    string
	Amount         int64
	Description    *string
	IdempotencyKey string
	RequestHash    string
	ResponseStatus int
}

// LedgerRepository defines persistence operations for the double-entry ledger.
type LedgerRepository interface {
	Ping(ctx context.Context) error
	ExecuteTransfer(ctx context.Context, params TransferParams) (*domain.Transaction, error)
	CreateAccount(ctx context.Context, userID string, currency domain.Currency) (*domain.Account, error)
	ListUserAccounts(ctx context.Context, userID string) ([]domain.Account, error)
	ListAccountTransactions(ctx context.Context, params ListAccountTransactionsParams) ([]domain.AccountTransaction, bool, error)
}

// NewPostgresPool creates and verifies a pgxpool connection pool for PostgreSQL.
func NewPostgresPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}

	poolCfg.MaxConns = 10
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return pool, nil
}

// PostgresRepo implements LedgerRepository backed by pgxpool.
type PostgresRepo struct {
	pool *pgxpool.Pool
}

// NewPostgresRepo constructs a PostgresRepo backed by the given connection pool.
func NewPostgresRepo(pool *pgxpool.Pool) *PostgresRepo {
	return &PostgresRepo{pool: pool}
}

func (r *PostgresRepo) Ping(ctx context.Context) error {
	return r.pool.Ping(ctx)
}

func (r *PostgresRepo) ExecuteTransfer(ctx context.Context, params TransferParams) (*domain.Transaction, error) {
	if params.Amount <= 0 {
		return nil, domain.ErrInvalidAmount
	}
	if params.FromAccountID == params.ToAccountID {
		return nil, domain.ErrSameAccount
	}

	var (
		ownsLock       bool
		committed      bool
		leaseExpiresAt time.Time
	)

	// Reserve key outside the transfer tx so concurrent duplicates see IN_PROGRESS immediately.
	// RETURNING expires_at serves as a fencing token against revived stalled requests.
	err := r.pool.QueryRow(ctx, `
		INSERT INTO idempotency_keys (user_id, key, request_hash, status, expires_at)
		VALUES ($1, $2, $3, $4, NOW() + INTERVAL '1 minute')
		ON CONFLICT (user_id, key) DO NOTHING
		RETURNING expires_at
	`, params.UserID, params.IdempotencyKey, params.RequestHash, domain.IdempotencyStatusInProgress).Scan(&leaseExpiresAt)
	if err == nil {
		ownsLock = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("reserve idempotency key: %w", mapPgError(err))
	}

	// Release IN_PROGRESS lock on failure using a bounded non-canceled context and fencing token.
	defer func() {
		if ownsLock && !committed {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbCleanupTimeout)
			defer cancel()
			_, _ = r.pool.Exec(cleanupCtx, `
				UPDATE idempotency_keys
				SET status = $1
				WHERE user_id = $2
				  AND key = $3
				  AND status = $4
				  AND expires_at = $5
			`, domain.IdempotencyStatusFailed, params.UserID, params.IdempotencyKey, domain.IdempotencyStatusInProgress, leaseExpiresAt)
		}
	}()

	if !ownsLock {
		var (
			existingHash   string
			existingStatus domain.IdempotencyStatus
			responseStatus *int
			responseBody   []byte
			isExpired      bool
		)
		err := r.pool.QueryRow(ctx, `
			SELECT request_hash, status, response_status, response_body, (expires_at <= NOW()) AS is_expired
			FROM idempotency_keys
			WHERE user_id = $1 AND key = $2
		`, params.UserID, params.IdempotencyKey).Scan(
			&existingHash,
			&existingStatus,
			&responseStatus,
			&responseBody,
			&isExpired,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Key was concurrently purged between INSERT and SELECT; let the caller retry.
				return nil, domain.ErrIdempotencyInProgress
			}
			return nil, fmt.Errorf("load existing idempotency key: %w", mapPgError(err))
		}

		// Expired COMPLETED keys can be recycled cleanly with a new payload.
		if existingStatus == domain.IdempotencyStatusCompleted && isExpired {
			err := r.pool.QueryRow(ctx, `
				UPDATE idempotency_keys
				SET request_hash = $1,
				    status = $2,
				    response_status = NULL,
				    response_body = NULL,
				    expires_at = NOW() + INTERVAL '1 minute'
				WHERE user_id = $3
				  AND key = $4
				  AND status = $5
				  AND expires_at <= NOW()
				RETURNING expires_at
			`, params.RequestHash, domain.IdempotencyStatusInProgress, params.UserID, params.IdempotencyKey, domain.IdempotencyStatusCompleted).Scan(&leaseExpiresAt)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, domain.ErrIdempotencyInProgress
				}
				return nil, fmt.Errorf("reclaim expired completed idempotency key: %w", mapPgError(err))
			}
			ownsLock = true
		} else {
			if existingHash != params.RequestHash {
				return nil, domain.ErrIdempotencyConflict
			}

			switch existingStatus {
			case domain.IdempotencyStatusInProgress:
				if !isExpired {
					return nil, domain.ErrIdempotencyInProgress
				}
				// Reclaim a stalled zombie key atomically; only one contender wins the new lease.
				err := r.pool.QueryRow(ctx, `
					UPDATE idempotency_keys
					SET status = $1,
					    expires_at = NOW() + INTERVAL '1 minute'
					WHERE user_id = $2
					  AND key = $3
					  AND status = $4
					  AND expires_at <= NOW()
					RETURNING expires_at
				`, domain.IdempotencyStatusInProgress, params.UserID, params.IdempotencyKey, domain.IdempotencyStatusInProgress).Scan(&leaseExpiresAt)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil, domain.ErrIdempotencyInProgress
					}
					return nil, fmt.Errorf("reclaim expired in-progress idempotency key: %w", mapPgError(err))
				}
				ownsLock = true

			case domain.IdempotencyStatusCompleted:
				var cached domain.Transaction
				if err := json.Unmarshal(responseBody, &cached); err != nil {
					return nil, fmt.Errorf("decode cached transfer response: %w", err)
				}
				return &cached, nil

			case domain.IdempotencyStatusFailed:
				err := r.pool.QueryRow(ctx, `
					UPDATE idempotency_keys
					SET status = $1,
					    expires_at = NOW() + INTERVAL '1 minute'
					WHERE user_id = $2
					  AND key = $3
					  AND status = $4
					RETURNING expires_at
				`, domain.IdempotencyStatusInProgress, params.UserID, params.IdempotencyKey, domain.IdempotencyStatusFailed).Scan(&leaseExpiresAt)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil, domain.ErrIdempotencyInProgress
					}
					return nil, fmt.Errorf("reclaim failed idempotency key: %w", mapPgError(err))
				}
				ownsLock = true
			}
		}
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", mapPgError(err))
	}

	// Safe no-op after Commit; bounded non-canceled ctx guarantees rollback even if client disconnected.
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbCleanupTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	// Lock accounts in canonical ID order to prevent deadlocks on opposing transfers.
	firstID, secondID := params.FromAccountID, params.ToAccountID
	if firstID > secondID {
		firstID, secondID = secondID, firstID
	}

	rows, err := tx.Query(ctx, `
		SELECT id, owner_id, currency, balance, type, system_code, status, created_at
		FROM accounts
		WHERE id IN ($1, $2)
		ORDER BY id ASC
		FOR UPDATE
	`, firstID, secondID)
	if err != nil {
		return nil, fmt.Errorf("lock accounts: %w", mapPgError(err))
	}
	defer rows.Close()

	accounts := make(map[string]domain.Account, 2)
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
			return nil, fmt.Errorf("scan accounts: %w", err)
		}
		accounts[acc.ID] = acc
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked accounts: %w", mapPgError(err))
	}
	// Release connection before issuing subsequent queries on tx.
	rows.Close()

	if len(accounts) != 2 {
		return nil, domain.ErrAccountNotFound
	}

	fromAcc, ok := accounts[params.FromAccountID]
	if !ok {
		return nil, domain.ErrAccountNotFound
	}
	toAcc, ok := accounts[params.ToAccountID]
	if !ok {
		return nil, domain.ErrAccountNotFound
	}

	// User-initiated transfers must not debit or credit system accounts directly.
	if fromAcc.Type != domain.AccountTypeUser || toAcc.Type != domain.AccountTypeUser {
		return nil, domain.ErrForbidden
	}

	if fromAcc.OwnerID == nil || *fromAcc.OwnerID != params.UserID {
		return nil, domain.ErrForbidden
	}

	if fromAcc.Status != domain.AccountStatusActive || toAcc.Status != domain.AccountStatusActive {
		return nil, domain.ErrAccountNotActive
	}
	if fromAcc.Currency != toAcc.Currency {
		return nil, domain.ErrCurrencyMismatch
	}
	if fromAcc.Balance < params.Amount {
		return nil, domain.ErrInsufficientFunds
	}

	// Relative update prevents lost updates under concurrent writes.
	debitTag, err := tx.Exec(ctx, `
		UPDATE accounts
		SET balance = balance - $1
		WHERE id = $2
	`, params.Amount, fromAcc.ID)
	if err != nil {
		return nil, fmt.Errorf("debit from account: %w", mapPgError(err))
	}
	if debitTag.RowsAffected() != 1 {
		return nil, domain.ErrAccountNotFound
	}

	creditTag, err := tx.Exec(ctx, `
		UPDATE accounts
		SET balance = balance + $1
		WHERE id = $2
	`, params.Amount, toAcc.ID)
	if err != nil {
		return nil, fmt.Errorf("credit to account: %w", mapPgError(err))
	}
	if creditTag.RowsAffected() != 1 {
		return nil, domain.ErrAccountNotFound
	}

	var createdTx domain.Transaction
	err = tx.QueryRow(ctx, `
		INSERT INTO transactions (type, status, description)
		VALUES ($1, $2, $3)
		RETURNING id, type, status, description, created_at
	`, domain.TransactionTypeTransfer, domain.TransactionStatusCompleted, params.Description).Scan(
		&createdTx.ID,
		&createdTx.Type,
		&createdTx.Status,
		&createdTx.Description,
		&createdTx.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert transaction: %w", mapPgError(err))
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO entries (transaction_id, account_id, amount)
		VALUES ($1, $2, $3),
		       ($1, $4, $5)
	`, createdTx.ID, fromAcc.ID, -params.Amount, toAcc.ID, params.Amount); err != nil {
		return nil, fmt.Errorf("insert entries: %w", mapPgError(err))
	}

	responseBody, err := json.Marshal(createdTx)
	if err != nil {
		return nil, fmt.Errorf("marshal transfer response: %w", err)
	}

	// Finalize idempotency state atomically with the ledger commit.
	// Fencing check (status, expires_at = leaseExpiresAt, expires_at > NOW()) aborts revived stalled requests.
	completeTag, err := tx.Exec(ctx, `
		UPDATE idempotency_keys
		SET status = $1,
		    response_status = $2,
		    response_body = $3,
		    expires_at = NOW() + INTERVAL '24 hours'
		WHERE user_id = $4
		  AND key = $5
		  AND status = $6
		  AND expires_at = $7
		  AND expires_at > NOW()
	`, domain.IdempotencyStatusCompleted, params.ResponseStatus, responseBody, params.UserID, params.IdempotencyKey, domain.IdempotencyStatusInProgress, leaseExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("complete idempotency key: %w", mapPgError(err))
	}
	if completeTag.RowsAffected() != 1 {
		return nil, domain.ErrIdempotencyConflict
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit transfer tx: %w", mapPgError(err))
	}

	committed = true
	return &createdTx, nil
}

func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	switch pgErr.Code {
	case "40P01", "40001":
		return fmt.Errorf("%w: %v", domain.ErrDeadlock, err)
	case "22003":
		return fmt.Errorf("%w: %v", domain.ErrAmountOverflow, err)
	case "22P02":
		return fmt.Errorf("%w: %v", domain.ErrInvalidInput, err)
	case "23505":
		if pgErr.ConstraintName == "uq_users_email" {
			return fmt.Errorf("%w: %v", domain.ErrEmailAlreadyExists, err)
		}
		return err
	case "23503":
		if pgErr.ConstraintName == "idempotency_keys_user_id_fkey" || pgErr.ConstraintName == "accounts_owner_id_fkey" {
			return fmt.Errorf("%w: %v", domain.ErrUserNotFound, err)
		}
		return fmt.Errorf("%w: %v", domain.ErrAccountNotFound, err)
	case "23514":
		if pgErr.ConstraintName == "chk_accounts_type_owner_balance" {
			return fmt.Errorf("%w: %v", domain.ErrInsufficientFunds, err)
		}
		return fmt.Errorf("%w: %v", domain.ErrInvalidInput, err)
	default:
		return err
	}
}
