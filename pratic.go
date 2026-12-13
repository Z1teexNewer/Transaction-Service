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

	// 1) Несуществующий UUID
	fakeID := "00000000-0000-0000-0000-000000000000"
	acc, err := GetAccountByID(ctx, pool, fakeID)
	fmt.Printf("GetAccountByID(fake): acc=%v, err=%v (is NotFound: %v)\n", acc, err, errors.Is(err, domain.ErrAccountNotFound))

<<<<<<< HEAD
	// 2) Реальный UUID
=======
	// 2) реальный UUID 
>>>>>>> f3b47fe56f1a24efd3266708259ea13c83a63a36
	realID := "e28b8891-3634-451b-821b-70641bdcbbec"
	acc, err = GetAccountByID(ctx, pool, realID)
	fmt.Printf("GetAccountByID(real): acc=%+v, err=%v\n", acc, err)

<<<<<<< HEAD
	//FreezeAccount
=======
>>>>>>> f3b47fe56f1a24efd3266708259ea13c83a63a36
	err = FreezeAccount(ctx, pool, fakeID)
	fmt.Printf("FreezeAccount(fake): err=%v (is NotFound: %v)\n", err, errors.Is(err, domain.ErrAccountNotFound))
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
