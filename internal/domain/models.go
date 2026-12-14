package domain

import "time"

type Currency string

const (
	CurrencyUSD Currency = "USD"
	CurrencyRUB Currency = "RUB"
	CurrencyEUR Currency = "EUR"
)

type AccountType string

const (
	AccountTypeUser   AccountType = "USER"
	AccountTypeSystem AccountType = "SYSTEM"
)

type AccountStatus string

const (
	AccountStatusActive AccountStatus = "ACTIVE"
	AccountStatusFrozen AccountStatus = "FROZEN"
	AccountStatusClosed AccountStatus = "CLOSED"
)

type SystemCode string

const (
	SystemCodeIssuance SystemCode = "ISSUANCE"
	SystemCodeFees     SystemCode = "FEES"
)

type TransactionType string

const (
	TransactionTypeTransfer   TransactionType = "TRANSFER"
	TransactionTypeDeposit    TransactionType = "DEPOSIT"
	TransactionTypeWithdrawal TransactionType = "WITHDRAWAL"
)

type TransactionStatus string

const (
	TransactionStatusPending   TransactionStatus = "PENDING"
	TransactionStatusCompleted TransactionStatus = "COMPLETED"
	TransactionStatusFailed    TransactionStatus = "FAILED"
)

type IdempotencyStatus string

const (
	IdempotencyStatusInProgress IdempotencyStatus = "IN_PROGRESS"
	IdempotencyStatusCompleted  IdempotencyStatus = "COMPLETED"
	IdempotencyStatusFailed     IdempotencyStatus = "FAILED"
)

type User struct {
	ID         string
	Username   string
	Email      string
	Passhash   string
	IsVerified bool
	CreatedAt  time.Time
}

type Account struct {
	ID         string
	OwnerID    *string
	Currency   Currency
	Balance    int64
	Type       AccountType
	SystemCode *SystemCode
	Status     AccountStatus
	CreatedAt  time.Time
}

type Transaction struct {
	ID          string
	Type        TransactionType
	Status      TransactionStatus
	Description *string
	CreatedAt   time.Time
}

type Entry struct {
	ID            string
	TransactionID string
	AccountID     string
	Amount        int64
	CreatedAt     time.Time
}

type AccountTransaction struct {
	EntryID       string
	TransactionID string
	Type          TransactionType
	Status        TransactionStatus
	Amount        int64
	Description   *string
	CreatedAt     time.Time
}

type IdempotencyKey struct {
	ID             string
	UserID         string
	Key            string
	RequestHash    string
	Status         IdempotencyStatus
	ResponseStatus *int
	ResponseBody   []byte
	CreatedAt      time.Time
	ExpiresAt      time.Time
}
