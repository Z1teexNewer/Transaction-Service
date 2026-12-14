package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"transaction-service/internal/domain"
	"transaction-service/internal/repository"
	"transaction-service/internal/service"
	"transaction-service/internal/transport/dto"
)

type stubRepo struct {
	users        map[string]*domain.User
	accounts     map[string]domain.Account
	transactions map[string][]domain.AccountTransaction
}

func newStubRepo() *stubRepo {
	return &stubRepo{
		users:        make(map[string]*domain.User),
		accounts:     make(map[string]domain.Account),
		transactions: make(map[string][]domain.AccountTransaction),
	}
}

const testAdminAPIKey = "admin-secret-key-at-least-32-bytes-long"

func (s *stubRepo) Ping(context.Context) error { return nil }

func (s *stubRepo) ExecuteTransfer(context.Context, repository.TransferParams) (*domain.Transaction, error) {
	return nil, domain.ErrInsufficientFunds
}

func (s *stubRepo) ExecuteDeposit(_ context.Context, p repository.DepositParams) (*domain.Transaction, error) {
	acc, ok := s.accounts[p.ToAccountID]
	if !ok {
		return nil, domain.ErrAccountNotFound
	}
	if acc.OwnerID == nil || *acc.OwnerID != p.UserID {
		return nil, domain.ErrForbidden
	}
	return &domain.Transaction{
		ID:          uuid.NewString(),
		Type:        domain.TransactionTypeDeposit,
		Status:      domain.TransactionStatusCompleted,
		Description: p.Description,
		CreatedAt:   time.Now().UTC(),
	}, nil
}

func (s *stubRepo) CreateAccount(_ context.Context, userID string, currency domain.Currency) (*domain.Account, error) {
	nonClosed := 0
	for _, existing := range s.accounts {
		if existing.Type == domain.AccountTypeUser &&
			existing.OwnerID != nil &&
			*existing.OwnerID == userID &&
			existing.Status != domain.AccountStatusClosed {
			nonClosed++
		}
	}
	if nonClosed >= 10 {
		return nil, domain.ErrAccountLimitReached
	}

	uid := userID
	acc := domain.Account{
		ID:        uuid.NewString(),
		OwnerID:   &uid,
		Currency:  currency,
		Balance:   0,
		Type:      domain.AccountTypeUser,
		Status:    domain.AccountStatusActive,
		CreatedAt: time.Now().UTC(),
	}
	s.accounts[acc.ID] = acc
	return &acc, nil
}

func (s *stubRepo) ListUserAccounts(_ context.Context, userID string) ([]domain.Account, error) {
	res := make([]domain.Account, 0)
	for _, acc := range s.accounts {
		if acc.Type == domain.AccountTypeUser && acc.OwnerID != nil && *acc.OwnerID == userID {
			res = append(res, acc)
		}
	}
	return res, nil
}

func (s *stubRepo) ListAccountTransactions(_ context.Context, params repository.ListAccountTransactionsParams) ([]domain.AccountTransaction, bool, error) {
	acc, ok := s.accounts[params.AccountID]
	if !ok {
		return nil, false, domain.ErrAccountNotFound
	}
	if acc.Type != domain.AccountTypeUser || acc.OwnerID == nil || *acc.OwnerID != params.UserID {
		return nil, false, domain.ErrForbidden
	}

	all := s.transactions[params.AccountID]
	filtered := make([]domain.AccountTransaction, 0, len(all))
	for _, item := range all {
		if params.Cursor != nil {
			if item.CreatedAt.After(params.Cursor.CreatedAt) ||
				(item.CreatedAt.Equal(params.Cursor.CreatedAt) && item.EntryID >= params.Cursor.EntryID) {
				continue
			}
		}
		filtered = append(filtered, item)
	}

	hasMore := false
	if len(filtered) > params.Limit {
		hasMore = true
		filtered = filtered[:params.Limit]
	}
	return filtered, hasMore, nil
}

func (s *stubRepo) CreateUser(_ context.Context, p repository.CreateUserParams) (*domain.User, error) {
	if _, ok := s.users[p.Email]; ok {
		return nil, domain.ErrEmailAlreadyExists
	}
	uid := uuid.NewString()
	u := &domain.User{ID: uid, Username: p.Username, Email: p.Email, Passhash: p.Passhash}
	s.users[p.Email] = u
	return u, nil
}

func (s *stubRepo) GetUserByEmail(_ context.Context, email string) (*domain.User, error) {
	u, ok := s.users[email]
	if !ok {
		return nil, domain.ErrUserNotFound
	}
	return u, nil
}

func TestHandler_AuthAndErrorContract(t *testing.T) {
	repo := newStubRepo()
	ledgerSvc := service.NewLedgerService(repo)
	authSvc := service.NewAuthService(repo, "0123456789abcdef0123456789abcdef", time.Hour)
	router := NewHandler(ledgerSvc, authSvc, testAdminAPIKey).Routes()

	// 1. Transfer without Authorization header -> 401 UNAUTHORIZED
	req := httptest.NewRequest(http.MethodPost, "/api/v1/transfers", bytes.NewBufferString(`{}`))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	var errResp dto.ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if errResp.Code != "UNAUTHORIZED" || errResp.Message == "" {
		t.Fatalf("unexpected error contract: %+v", errResp)
	}

	// 2. Register -> 201 with user_id, access_token
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(`{
		"username": "alice",
		"email": "Alice@Example.com",
		"password": "password123"
	}`))
	regRec := httptest.NewRecorder()
	router.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", regRec.Code, regRec.Body.String())
	}
	var authResp dto.AuthResponse
	if err := json.NewDecoder(regRec.Body).Decode(&authResp); err != nil {
		t.Fatalf("decode auth response: %v", err)
	}
	if authResp.AccessToken == "" || authResp.UserID == "" {
		t.Fatalf("unexpected auth response: %+v", authResp)
	}

	// 3. Authenticated transfer returning domain ErrInsufficientFunds -> 409 INSUFFICIENT_FUNDS
	trBody := `{"from_account_id":"` + uuid.NewString() + `","to_account_id":"` + uuid.NewString() + `","amount":100}`
	trReq := httptest.NewRequest(http.MethodPost, "/api/v1/transfers", bytes.NewBufferString(trBody))
	trReq.Header.Set("Authorization", "Bearer "+authResp.AccessToken)
	trReq.Header.Set("Idempotency-Key", "test-key-1")
	trRec := httptest.NewRecorder()
	router.ServeHTTP(trRec, trReq)
	if trRec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", trRec.Code, trRec.Body.String())
	}
	errResp = dto.ErrorResponse{}
	if err := json.NewDecoder(trRec.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if errResp.Code != "INSUFFICIENT_FUNDS" {
		t.Fatalf("expected INSUFFICIENT_FUNDS, got %+v", errResp)
	}
}

func TestHandler_AccountsAndHistoryKeysetIDOR(t *testing.T) {
	repo := newStubRepo()
	ledgerSvc := service.NewLedgerService(repo)
	authSvc := service.NewAuthService(repo, "0123456789abcdef0123456789abcdef", time.Hour)
	router := NewHandler(ledgerSvc, authSvc, testAdminAPIKey).Routes()

	register := func(username, email string) dto.AuthResponse {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(
			`{"username":"`+username+`","email":"`+email+`","password":"password123"}`,
		))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("register %s failed: %d %s", email, rec.Code, rec.Body.String())
		}
		var resp dto.AuthResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode auth response: %v", err)
		}
		return resp
	}

	alice := register("alice", "alice@example.com")
	bob := register("bob", "bob@example.com")

	// Create account for Alice
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", bytes.NewBufferString(`{"currency":"rub"}`))
	createReq.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	createRec := httptest.NewRecorder()
	router.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create account expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var createdAcc dto.AccountResponse
	if err := json.NewDecoder(createRec.Body).Decode(&createdAcc); err != nil {
		t.Fatalf("decode created account: %v", err)
	}
	if createdAcc.Currency != "RUB" || createdAcc.Status != "ACTIVE" {
		t.Fatalf("unexpected account: %+v", createdAcc)
	}

	// List Alice's accounts -> 1 account; Bob's accounts -> 0 accounts
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/accounts", nil)
	listReq.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list accounts expected 200, got %d", listRec.Code)
	}
	var listResp dto.ListAccountsResponse
	if err := json.NewDecoder(listRec.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode list accounts: %v", err)
	}
	if len(listResp.Accounts) != 1 || listResp.Accounts[0].ID != createdAcc.ID {
		t.Fatalf("unexpected accounts list: %+v", listResp.Accounts)
	}

	// Seed 3 ordered history items (newest first)
	base := time.Now().UTC().Truncate(time.Microsecond)
	repo.transactions[createdAcc.ID] = []domain.AccountTransaction{
		{EntryID: uuid.NewString(), TransactionID: uuid.NewString(), Type: domain.TransactionTypeDeposit, Status: domain.TransactionStatusCompleted, Amount: 500, CreatedAt: base.Add(2 * time.Second)},
		{EntryID: uuid.NewString(), TransactionID: uuid.NewString(), Type: domain.TransactionTypeTransfer, Status: domain.TransactionStatusCompleted, Amount: -200, CreatedAt: base.Add(1 * time.Second)},
		{EntryID: uuid.NewString(), TransactionID: uuid.NewString(), Type: domain.TransactionTypeDeposit, Status: domain.TransactionStatusCompleted, Amount: 1000, CreatedAt: base},
	}

	// IDOR: Bob tries to read Alice's account history -> 403 FORBIDDEN
	idorReq := httptest.NewRequest(http.MethodGet, "/api/v1/accounts/"+createdAcc.ID+"/transactions", nil)
	idorReq.Header.Set("Authorization", "Bearer "+bob.AccessToken)
	idorRec := httptest.NewRecorder()
	router.ServeHTTP(idorRec, idorReq)
	if idorRec.Code != http.StatusForbidden {
		t.Fatalf("IDOR expected 403, got %d: %s", idorRec.Code, idorRec.Body.String())
	}

	// Page 1 (limit=2) -> 2 items, has_more=true, next_cursor!=nil
	p1Req := httptest.NewRequest(http.MethodGet, "/api/v1/accounts/"+createdAcc.ID+"/transactions?limit=2", nil)
	p1Req.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	p1Rec := httptest.NewRecorder()
	router.ServeHTTP(p1Rec, p1Req)
	if p1Rec.Code != http.StatusOK {
		t.Fatalf("page 1 expected 200, got %d: %s", p1Rec.Code, p1Rec.Body.String())
	}
	var p1 dto.ListAccountTransactionsResponse
	if err := json.NewDecoder(p1Rec.Body).Decode(&p1); err != nil {
		t.Fatalf("decode page 1: %v", err)
	}
	if len(p1.Items) != 2 || !p1.HasMore || p1.NextCursor == nil {
		t.Fatalf("unexpected page 1: %+v", p1)
	}

	// Page 2 using next_cursor -> 1 item, has_more=false, next_cursor=nil
	p2Req := httptest.NewRequest(http.MethodGet, "/api/v1/accounts/"+createdAcc.ID+"/transactions?limit=2&cursor="+*p1.NextCursor, nil)
	p2Req.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	p2Rec := httptest.NewRecorder()
	router.ServeHTTP(p2Rec, p2Req)
	if p2Rec.Code != http.StatusOK {
		t.Fatalf("page 2 expected 200, got %d: %s", p2Rec.Code, p2Rec.Body.String())
	}
	var p2 dto.ListAccountTransactionsResponse
	if err := json.NewDecoder(p2Rec.Body).Decode(&p2); err != nil {
		t.Fatalf("decode page 2: %v", err)
	}
	if len(p2.Items) != 1 || p2.HasMore || p2.NextCursor != nil {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	// Closed accounts do not count toward the 10-account limit, 11th non-closed returns 409 ACCOUNT_LIMIT_REACHED.
	closedOwner := alice.UserID
	repo.accounts[uuid.NewString()] = domain.Account{
		ID: uuid.NewString(), OwnerID: &closedOwner, Currency: domain.CurrencyUSD,
		Type: domain.AccountTypeUser, Status: domain.AccountStatusClosed,
	}
	for i := 0; i < 9; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", bytes.NewBufferString(`{"currency":"USD"}`))
		req.Header.Set("Authorization", "Bearer "+alice.AccessToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("account #%d expected 201, got %d: %s", i+2, rec.Code, rec.Body.String())
		}
	}
	limitReq := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", bytes.NewBufferString(`{"currency":"EUR"}`))
	limitReq.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	limitRec := httptest.NewRecorder()
	router.ServeHTTP(limitRec, limitReq)
	if limitRec.Code != http.StatusConflict {
		t.Fatalf("11th non-closed account expected 409, got %d: %s", limitRec.Code, limitRec.Body.String())
	}
	var limitErr dto.ErrorResponse
	if err := json.NewDecoder(limitRec.Body).Decode(&limitErr); err != nil {
		t.Fatalf("decode limit error: %v", err)
	}
	if limitErr.Code != "ACCOUNT_LIMIT_REACHED" {
		t.Fatalf("expected ACCOUNT_LIMIT_REACHED, got %+v", limitErr)
	}
}

func TestHandler_DepositsAdminKeyAndAuth(t *testing.T) {
	repo := newStubRepo()
	ledgerSvc := service.NewLedgerService(repo)
	authSvc := service.NewAuthService(repo, "0123456789abcdef0123456789abcdef", time.Hour)
	router := NewHandler(ledgerSvc, authSvc, testAdminAPIKey).Routes()

	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(
		`{"username":"alice","email":"alice@example.com","password":"password123"}`,
	))
	regRec := httptest.NewRecorder()
	router.ServeHTTP(regRec, regReq)
	var alice dto.AuthResponse
	_ = json.NewDecoder(regRec.Body).Decode(&alice)

	accReq := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", bytes.NewBufferString(`{"currency":"RUB"}`))
	accReq.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	accRec := httptest.NewRecorder()
	router.ServeHTTP(accRec, accReq)
	var acc dto.AccountResponse
	_ = json.NewDecoder(accRec.Body).Decode(&acc)

	body := `{"account_id":"` + acc.ID + `","amount":5000,"description":"initial topup"}`

	// Missing X-Admin-Key -> 401 UNAUTHORIZED
	r1 := httptest.NewRequest(http.MethodPost, "/api/v1/deposits", bytes.NewBufferString(body))
	r1.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	r1.Header.Set("Idempotency-Key", "dep-1")
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, r1)
	if w1.Code != http.StatusUnauthorized {
		t.Fatalf("missing X-Admin-Key expected 401, got %d", w1.Code)
	}

	// Wrong X-Admin-Key -> 401 UNAUTHORIZED
	r2 := httptest.NewRequest(http.MethodPost, "/api/v1/deposits", bytes.NewBufferString(body))
	r2.Header.Set("X-Admin-Key", "wrong-key")
	r2.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	r2.Header.Set("Idempotency-Key", "dep-2")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, r2)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("wrong X-Admin-Key expected 401, got %d", w2.Code)
	}

	// Valid X-Admin-Key without JWT -> 401 UNAUTHORIZED
	r3 := httptest.NewRequest(http.MethodPost, "/api/v1/deposits", bytes.NewBufferString(body))
	r3.Header.Set("X-Admin-Key", testAdminAPIKey)
	r3.Header.Set("Idempotency-Key", "dep-3")
	w3 := httptest.NewRecorder()
	router.ServeHTTP(w3, r3)
	if w3.Code != http.StatusUnauthorized {
		t.Fatalf("missing JWT expected 401, got %d", w3.Code)
	}

	// Valid X-Admin-Key + JWT -> 201 Created
	r4 := httptest.NewRequest(http.MethodPost, "/api/v1/deposits", bytes.NewBufferString(body))
	r4.Header.Set("X-Admin-Key", testAdminAPIKey)
	r4.Header.Set("Authorization", "Bearer "+alice.AccessToken)
	r4.Header.Set("Idempotency-Key", "dep-4")
	w4 := httptest.NewRecorder()
	router.ServeHTTP(w4, r4)
	if w4.Code != http.StatusCreated {
		t.Fatalf("valid deposit expected 201, got %d: %s", w4.Code, w4.Body.String())
	}
	var depResp dto.DepositResponse
	if err := json.NewDecoder(w4.Body).Decode(&depResp); err != nil {
		t.Fatalf("decode deposit response: %v", err)
	}
	if depResp.Type != "DEPOSIT" || depResp.Status != "COMPLETED" || depResp.TransactionID == "" {
		t.Fatalf("unexpected deposit response: %+v", depResp)
	}
}
