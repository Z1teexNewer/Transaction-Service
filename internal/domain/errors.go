package domain

import "errors"

var (
	ErrNotImplemented        = errors.New("not implemented")
	ErrAccountNotFound       = errors.New("account not found")
	ErrAccountNotActive      = errors.New("account is not active")
	ErrAccountLimitReached   = errors.New("maximum number of non-closed accounts reached")
	ErrInsufficientFunds     = errors.New("insufficient funds")
	ErrSameAccount           = errors.New("source and destination accounts must differ")
	ErrCurrencyMismatch      = errors.New("account currencies do not match")
	ErrInvalidAmount         = errors.New("amount must be greater than zero")
	ErrInvalidInput          = errors.New("invalid input")
	ErrAmountOverflow        = errors.New("amount exceeds balance limit")
	ErrUserNotFound          = errors.New("user not found")
	ErrEmailAlreadyExists    = errors.New("email already exists")
	ErrInvalidCredentials    = errors.New("invalid email or password")
	ErrUnauthorized          = errors.New("unauthorized")
	ErrForbidden             = errors.New("forbidden")
	ErrIdempotencyConflict   = errors.New("idempotency key reused with different payload")
	ErrIdempotencyInProgress = errors.New("request with this idempotency key is still in progress")
	ErrDeadlock              = errors.New("transaction deadlock detected")
)
