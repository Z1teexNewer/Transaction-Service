package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"transaction-service/internal/domain"
)

// CreateUserParams holds validated data required to create a user.
type CreateUserParams struct {
	Username string
	Email    string
	Passhash string
}

// AuthRepository defines persistence operations for user registration and authentication.
type AuthRepository interface {
	CreateUser(ctx context.Context, params CreateUserParams) (*domain.User, error)
	GetUserByEmail(ctx context.Context, email string) (*domain.User, error)
}

func (r *PostgresRepo) CreateUser(ctx context.Context, params CreateUserParams) (*domain.User, error) {
	var user domain.User
	err := r.pool.QueryRow(ctx, `
		INSERT INTO users (username, email, passhash)
		VALUES ($1, $2, $3)
		RETURNING id, username, email, passhash, is_verified, created_at
	`, params.Username, params.Email, params.Passhash).Scan(
		&user.ID,
		&user.Username,
		&user.Email,
		&user.Passhash,
		&user.IsVerified,
		&user.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert user: %w", mapPgError(err))
	}

	return &user, nil
}

func (r *PostgresRepo) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	var user domain.User
	err := r.pool.QueryRow(ctx, `
		SELECT id, username, email, passhash, is_verified, created_at
		FROM users
		WHERE email = $1
	`, email).Scan(
		&user.ID,
		&user.Username,
		&user.Email,
		&user.Passhash,
		&user.IsVerified,
		&user.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrUserNotFound
		}
		return nil, fmt.Errorf("get user by email: %w", mapPgError(err))
	}

	return &user, nil
}
