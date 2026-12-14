package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"transaction-service/internal/domain"
	"transaction-service/internal/repository"
)

const (
	maxDeadlockRetries  = 3
	deadlockRetryBaseMs = 25 * time.Millisecond
)

// TransferInput carries validated application-level inputs for a transfer operation.
type TransferInput struct {
	UserID         string
	FromAccountID  string
	ToAccountID    string
	Amount         int64
	Description    *string
	IdempotencyKey string
	ResponseStatus int
}

// DepositInput carries validated application-level inputs for a deposit operation.
type DepositInput struct {
	UserID         string
	ToAccountID    string
	Amount         int64
	Description    *string
	IdempotencyKey string
	ResponseStatus int
}

// LedgerService implements core financial business rules on top of LedgerRepository.
type LedgerService struct {
	repo repository.LedgerRepository
}

// NewLedgerService creates a LedgerService with its repository dependency.
func NewLedgerService(repo repository.LedgerRepository) *LedgerService {
	return &LedgerService{repo: repo}
}

func (s *LedgerService) HealthCheck(ctx context.Context) error {
	return s.repo.Ping(ctx)
}

func (s *LedgerService) Transfer(ctx context.Context, input TransferInput) (*domain.Transaction, error) {
	if input.Amount <= 0 {
		return nil, domain.ErrInvalidAmount
	}
	if input.FromAccountID == input.ToAccountID {
		return nil, domain.ErrSameAccount
	}

	requestHash, err := computeTransferRequestHash(input)
	if err != nil {
		return nil, fmt.Errorf("compute transfer request hash: %w", err)
	}

	params := repository.TransferParams{
		UserID:         input.UserID,
		FromAccountID:  input.FromAccountID,
		ToAccountID:    input.ToAccountID,
		Amount:         input.Amount,
		Description:    input.Description,
		IdempotencyKey: input.IdempotencyKey,
		RequestHash:    requestHash,
		ResponseStatus: input.ResponseStatus,
	}

	for attempt := 0; attempt < maxDeadlockRetries; attempt++ {
		tx, err := s.repo.ExecuteTransfer(ctx, params)
		if err == nil {
			return tx, nil
		}
		if !errors.Is(err, domain.ErrDeadlock) || attempt == maxDeadlockRetries-1 {
			return nil, err
		}

		// Back off briefly before retrying transient deadlock errors.
		timer := time.NewTimer(time.Duration(attempt+1) * deadlockRetryBaseMs)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	return nil, domain.ErrDeadlock
}

func (s *LedgerService) Deposit(ctx context.Context, input DepositInput) (*domain.Transaction, error) {
	if input.Amount <= 0 {
		return nil, domain.ErrInvalidAmount
	}

	requestHash, err := computeDepositRequestHash(input)
	if err != nil {
		return nil, fmt.Errorf("compute deposit request hash: %w", err)
	}

	params := repository.DepositParams{
		UserID:         input.UserID,
		ToAccountID:    input.ToAccountID,
		Amount:         input.Amount,
		Description:    input.Description,
		IdempotencyKey: input.IdempotencyKey,
		RequestHash:    requestHash,
		ResponseStatus: input.ResponseStatus,
	}

	for attempt := 0; attempt < maxDeadlockRetries; attempt++ {
		tx, err := s.repo.ExecuteDeposit(ctx, params)
		if err == nil {
			return tx, nil
		}
		if !errors.Is(err, domain.ErrDeadlock) || attempt == maxDeadlockRetries-1 {
			return nil, err
		}

		timer := time.NewTimer(time.Duration(attempt+1) * deadlockRetryBaseMs)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	return nil, domain.ErrDeadlock
}

// Deterministic payload ensures identical transfer inputs yield the same hash regardless of JSON formatting.
type transferHashPayload struct {
	Operation     string  `json:"operation"`
	FromAccountID string  `json:"from_account_id"`
	ToAccountID   string  `json:"to_account_id"`
	Amount        int64   `json:"amount"`
	Description   *string `json:"description"`
}

func computeTransferRequestHash(input TransferInput) (string, error) {
	raw, err := json.Marshal(transferHashPayload{
		Operation:     string(domain.TransactionTypeTransfer),
		FromAccountID: input.FromAccountID,
		ToAccountID:   input.ToAccountID,
		Amount:        input.Amount,
		Description:   input.Description,
	})
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

type depositHashPayload struct {
	Operation   string  `json:"operation"`
	ToAccountID string  `json:"to_account_id"`
	Amount      int64   `json:"amount"`
	Description *string `json:"description"`
}

func computeDepositRequestHash(input DepositInput) (string, error) {
	raw, err := json.Marshal(depositHashPayload{
		Operation:   string(domain.TransactionTypeDeposit),
		ToAccountID: input.ToAccountID,
		Amount:      input.Amount,
		Description: input.Description,
	})
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
