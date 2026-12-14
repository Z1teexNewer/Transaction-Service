package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"transaction-service/internal/domain"
	"transaction-service/internal/repository"
)

const (
	DefaultTransactionsLimit = 20
	MaxTransactionsLimit     = 100
)

// ListAccountTransactionsInput carries pagination and ownership parameters for history queries.
type ListAccountTransactionsInput struct {
	UserID    string
	AccountID string
	Limit     int
	Cursor    string
}

// AccountTransactionsPage holds a single keyset-paginated slice of account history.
type AccountTransactionsPage struct {
	Items      []domain.AccountTransaction
	Limit      int
	HasMore    bool
	NextCursor *string
}

type encodedCursor struct {
	CreatedAt string `json:"created_at"`
	EntryID   string `json:"entry_id"`
}

func (s *LedgerService) CreateAccount(ctx context.Context, userID, rawCurrency string) (*domain.Account, error) {
	currency, err := parseCurrency(rawCurrency)
	if err != nil {
		return nil, err
	}
	return s.repo.CreateAccount(ctx, userID, currency)
}

func (s *LedgerService) ListUserAccounts(ctx context.Context, userID string) ([]domain.Account, error) {
	return s.repo.ListUserAccounts(ctx, userID)
}

func (s *LedgerService) ListAccountTransactions(ctx context.Context, input ListAccountTransactionsInput) (*AccountTransactionsPage, error) {
	limit := input.Limit
	if limit == 0 {
		limit = DefaultTransactionsLimit
	}
	if limit < 0 || limit > MaxTransactionsLimit {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", domain.ErrInvalidInput, MaxTransactionsLimit)
	}

	var cursor *repository.TransactionCursor
	if rawCursor := strings.TrimSpace(input.Cursor); rawCursor != "" {
		decoded, err := decodeTransactionCursor(rawCursor)
		if err != nil {
			return nil, err
		}
		cursor = decoded
	}

	items, hasMore, err := s.repo.ListAccountTransactions(ctx, repository.ListAccountTransactionsParams{
		UserID:    input.UserID,
		AccountID: input.AccountID,
		Limit:     limit,
		Cursor:    cursor,
	})
	if err != nil {
		return nil, err
	}

	var nextCursor *string
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		encoded, err := encodeTransactionCursor(last.CreatedAt, last.EntryID)
		if err != nil {
			return nil, fmt.Errorf("encode next cursor: %w", err)
		}
		nextCursor = &encoded
	}

	return &AccountTransactionsPage{
		Items:      items,
		Limit:      limit,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}

func parseCurrency(raw string) (domain.Currency, error) {
	trimmed := strings.ToUpper(strings.TrimSpace(raw))
	switch domain.Currency(trimmed) {
	case domain.CurrencyUSD, domain.CurrencyRUB, domain.CurrencyEUR:
		return domain.Currency(trimmed), nil
	default:
		return "", fmt.Errorf("%w: currency must be one of USD, RUB, EUR", domain.ErrInvalidInput)
	}
}

func encodeTransactionCursor(createdAt time.Time, entryID string) (string, error) {
	raw, err := json.Marshal(encodedCursor{
		CreatedAt: createdAt.UTC().Format(time.RFC3339Nano),
		EntryID:   entryID,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeTransactionCursor(raw string) (*repository.TransactionCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cursor", domain.ErrInvalidInput)
	}

	var payload encodedCursor
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return nil, fmt.Errorf("%w: invalid cursor", domain.ErrInvalidInput)
	}

	createdAt, err := time.Parse(time.RFC3339Nano, payload.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cursor timestamp", domain.ErrInvalidInput)
	}

	entryID, err := uuid.Parse(strings.TrimSpace(payload.EntryID))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cursor entry_id", domain.ErrInvalidInput)
	}

	return &repository.TransactionCursor{
		CreatedAt: createdAt,
		EntryID:   entryID.String(),
	}, nil
}
