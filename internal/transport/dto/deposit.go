package dto

import "time"

type DepositRequest struct {
	AccountID   string  `json:"account_id"`
	Amount      int64   `json:"amount"`
	Description *string `json:"description,omitempty"`
}

type DepositResponse struct {
	TransactionID string    `json:"transaction_id"`
	Type          string    `json:"type"`
	Status        string    `json:"status"`
	Description   *string   `json:"description,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}
