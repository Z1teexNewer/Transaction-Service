package dto

import "time"

type CreateAccountRequest struct {
	Currency string `json:"currency"`
}

type AccountResponse struct {
	ID        string    `json:"id"`
	Currency  string    `json:"currency"`
	Balance   int64     `json:"balance"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

type ListAccountsResponse struct {
	Accounts []AccountResponse `json:"accounts"`
}

type AccountTransactionItem struct {
	EntryID       string    `json:"entry_id"`
	TransactionID string    `json:"transaction_id"`
	Type          string    `json:"type"`
	Status        string    `json:"status"`
	Amount        int64     `json:"amount"`
	Description   *string   `json:"description,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

type ListAccountTransactionsResponse struct {
	Items      []AccountTransactionItem `json:"items"`
	Limit      int                      `json:"limit"`
	HasMore    bool                     `json:"has_more"`
	NextCursor *string                  `json:"next_cursor,omitempty"`
}
