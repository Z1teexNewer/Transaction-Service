package main

//Повтор прошлого, опомниться

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"transaction-service/internal/config"
	"transaction-service/internal/domain"
	"transaction-service/internal/repository"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	pool, err := repository.NewPostgresPool(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("connect db: %v", err)
	}
	defer pool.Close()

	fmt.Println("Connected to PostgreSQL!")



	//ТЕСТЫ ВАААА

	// // 1) Несуществующий UUID
	// fakeID := "00000000-0000-0000-0000-000000000000"
	// acc, err := GetAccountByID(ctx, pool, fakeID)
	// fmt.Printf("GetAccountByID(fake): acc=%v, err=%v (is NotFound: %v)\n", acc, err, errors.Is(err, domain.ErrAccountNotFound))

	// // 2) реальный UUID
	// realID := "e28b8891-3634-451b-821b-70641bdcbbec"
	// acc, err = GetAccountByID(ctx, pool, realID)
	// fmt.Printf("GetAccountByID(real): acc=%+v, err=%v\n", acc, err)

	// err = FreezeAccount(ctx, pool, fakeID)
	// fmt.Printf("FreezeAccount(fake): err=%v (is NotFound: %v)\n", err, errors.Is(err, domain.ErrAccountNotFound))

	// realuserID := "04b28368-1e76-4b3a-8db1-836187be4417"
	// accs, err := GetUserAccounts(ctx, pool, realuserID)
	// fmt.Printf("GetUserAccounts(real): accs=%+v, err=%v\n", accs, err)

	userID, accID, err := CreateUserWithAccount(ctx, pool, "alice", "alice@gmail.com", domain.CurrencyUSD)
	fmt.Printf("CreateUserWithAccount(REAL): userID=%+v, accID=%+v, err=%v\n", userID, accID, err)

	fakeuserID, fakeaccID, err := CreateUserWithAccount(ctx, pool, "alice2", "alice2@gmail.com", domain.Currency("BTC"))
	fmt.Printf("CreateUserWithAccount(FAKE): fakeuserID=%+v, fakeaccID=%+v, err=%v\n", fakeuserID, fakeaccID, err)
}

func CreateUserWithAccount(
	ctx context.Context,
	pool *pgxpool.Pool,
	username, email string,
	currency domain.Currency,) (string, string, error) {

		tx, err := pool.Begin(ctx)
		if err != nil {
			return "", "", fmt.Errorf("Begin tx: %w", err)
		}
		defer tx.Rollback(ctx)

		var newUserID string
		err = tx.QueryRow(ctx, `
		INSERT INTO users (username, email, passhash, is_verified)
		VALUES ($1, $2, $3, $4)
		RETURNING id
		`, username, email, "dummy_hash", true).Scan(&newUserID)
		if err != nil {
			return "", "", fmt.Errorf("create user: %w", err)
		}

		var newAccountID string
		err = tx.QueryRow(ctx, `
		INSERT INTO accounts (owner_id, currency, balance, type, status)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id
		`, newUserID, currency, 0, domain.AccountTypeUser, domain.AccountStatusActive).Scan(&newAccountID)
		if err != nil {
			return "", "", fmt.Errorf("create account: %w", err)
		}

		if err := tx.Commit(ctx); err != nil {
			return "", "", fmt.Errorf("commit tx: %w", err)
		}

		return newUserID, newAccountID, nil
}


func GetAccountByID(ctx context.Context, pool *pgxpool.Pool, accountID string) (*domain.Account, error) {
	var acc domain.Account
	row := pool.QueryRow(ctx, `
		SELECT id, owner_id, currency, balance, type, system_code, status, created_at
		FROM accounts
		WHERE id = $1
	`, accountID)

	if err := row.Scan(
		&acc.ID,
		&acc.OwnerID,
		&acc.Currency,
		&acc.Balance,
		&acc.Type,
		&acc.SystemCode,
		&acc.Status,
		&acc.CreatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrAccountNotFound
		}
		return nil, fmt.Errorf("get account: %w", err)
	}
	return &acc, nil
}

func FreezeAccount(ctx context.Context, pool *pgxpool.Pool, accountID string) error {
	tag, err := pool.Exec(ctx, `
		UPDATE accounts
		SET status = $1
		WHERE id = $2
	`, domain.AccountStatusFrozen, accountID)

	if err != nil {
		return fmt.Errorf("freeze account %s: %w", accountID, err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrAccountNotFound
	}
	return nil
}

func GetUserAccounts(ctx context.Context, pool *pgxpool.Pool, ownerID string) ([]domain.Account, error) {
	rows, err := pool.Query(ctx, `
	SELECT id, owner_id, currency, balance, type, system_code, status, created_at
	FROM accounts
	WHERE owner_id = $1
	ORDER BY created_at ASC
	`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("get user accounts: %w", err)
	}
	defer rows.Close()

	var accounts []domain.Account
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
			return nil, fmt.Errorf("user accounts: %w", err)
		}
		accounts = append(accounts, acc)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("user accounts rows: %w", err)
	}

	return accounts, nil
}