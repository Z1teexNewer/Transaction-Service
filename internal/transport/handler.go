package transport

//TODO: 
import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"transaction-service/internal/domain"
	"transaction-service/internal/service"
	"transaction-service/internal/transport/dto"
)

const maxRequestBodyBytes int64 = 1 << 20 // 1 MiB

// Handler exposes HTTP endpoints and delegates business operations to services.
type Handler struct {
	ledger      *service.LedgerService
	auth        *service.AuthService
	adminAPIKey []byte
}

// NewHandler creates an HTTP Handler wired to the given services and internal admin key.
func NewHandler(ledger *service.LedgerService, auth *service.AuthService, adminAPIKey string) *Handler {
	return &Handler{
		ledger:      ledger,
		auth:        auth,
		adminAPIKey: []byte(adminAPIKey),
	}
}

// Routes builds the HTTP router for the service.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("POST /api/v1/auth/register", h.handleRegister)
	mux.HandleFunc("POST /api/v1/auth/login", h.handleLogin)
	mux.HandleFunc("POST /api/v1/accounts", h.authMiddleware(h.handleCreateAccount))
	mux.HandleFunc("GET /api/v1/accounts", h.authMiddleware(h.handleListAccounts))
	mux.HandleFunc("GET /api/v1/accounts/{id}/transactions", h.authMiddleware(h.handleListAccountTransactions))
	mux.HandleFunc("POST /api/v1/deposits", h.adminKeyMiddleware(h.authMiddleware(h.handleDeposit)))
	mux.HandleFunc("POST /api/v1/transfers", h.authMiddleware(h.handleTransfer))
	return mux
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := h.ledger.HealthCheck(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req dto.RegisterRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	res, err := h.auth.Register(r.Context(), service.RegisterInput{
		Username: req.Username,
		Email:    req.Email,
		Password: req.Password,
	})
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, dto.AuthResponse{
		UserID:      res.UserID,
		AccessToken: res.AccessToken,
	})
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req dto.LoginRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	res, err := h.auth.Login(r.Context(), service.LoginInput{
		Email:    req.Email,
		Password: req.Password,
	})
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, dto.AuthResponse{
		UserID:      res.UserID,
		AccessToken: res.AccessToken,
	})
}

func (h *Handler) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	var req dto.CreateAccountRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	acc, err := h.ledger.CreateAccount(r.Context(), userID, req.Currency)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, dto.AccountResponse{
		ID:        acc.ID,
		Currency:  string(acc.Currency),
		Balance:   acc.Balance,
		Status:    string(acc.Status),
		CreatedAt: acc.CreatedAt,
	})
}

func (h *Handler) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	accounts, err := h.ledger.ListUserAccounts(r.Context(), userID)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	resp := make([]dto.AccountResponse, 0, len(accounts))
	for _, acc := range accounts {
		resp = append(resp, dto.AccountResponse{
			ID:        acc.ID,
			Currency:  string(acc.Currency),
			Balance:   acc.Balance,
			Status:    string(acc.Status),
			CreatedAt: acc.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, dto.ListAccountsResponse{Accounts: resp})
}

func (h *Handler) handleListAccountTransactions(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	accountID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "account id must be a valid UUID")
		return
	}

	limit := 0
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil || parsedLimit <= 0 || parsedLimit > service.MaxTransactionsLimit {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "limit must be an integer between 1 and 100")
			return
		}
		limit = parsedLimit
	}

	page, err := h.ledger.ListAccountTransactions(r.Context(), service.ListAccountTransactionsInput{
		UserID:    userID,
		AccountID: accountID.String(),
		Limit:     limit,
		Cursor:    r.URL.Query().Get("cursor"),
	})
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	items := make([]dto.AccountTransactionItem, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, dto.AccountTransactionItem{
			EntryID:       item.EntryID,
			TransactionID: item.TransactionID,
			Type:          string(item.Type),
			Status:        string(item.Status),
			Amount:        item.Amount,
			Description:   item.Description,
			CreatedAt:     item.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, dto.ListAccountTransactionsResponse{
		Items:      items,
		Limit:      page.Limit,
		HasMore:    page.HasMore,
		NextCursor: page.NextCursor,
	})
}

func (h *Handler) handleDeposit(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Idempotency-Key header is required")
		return
	}

	var req dto.DepositRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	accountID, err := uuid.Parse(strings.TrimSpace(req.AccountID))
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "account_id must be a valid UUID")
		return
	}

	tx, err := h.ledger.Deposit(r.Context(), service.DepositInput{
		UserID:         userID,
		ToAccountID:    accountID.String(),
		Amount:         req.Amount,
		Description:    req.Description,
		IdempotencyKey: idempotencyKey,
		ResponseStatus: http.StatusCreated,
	})
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, dto.DepositResponse{
		TransactionID: tx.ID,
		Type:          string(tx.Type),
		Status:        string(tx.Status),
		Description:   tx.Description,
		CreatedAt:     tx.CreatedAt,
	})
}

func (h *Handler) handleTransfer(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Idempotency-Key header is required")
		return
	}

	var req dto.TransferRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	fromAccountID, err := uuid.Parse(strings.TrimSpace(req.FromAccountID))
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "from_account_id must be a valid UUID")
		return
	}
	toAccountID, err := uuid.Parse(strings.TrimSpace(req.ToAccountID))
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "to_account_id must be a valid UUID")
		return
	}

	tx, err := h.ledger.Transfer(r.Context(), service.TransferInput{
		UserID:         userID,
		FromAccountID:  fromAccountID.String(),
		ToAccountID:    toAccountID.String(),
		Amount:         req.Amount,
		Description:    req.Description,
		IdempotencyKey: idempotencyKey,
		ResponseStatus: http.StatusCreated,
	})
	if err != nil {
		h.writeDomainError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, dto.TransferResponse{
		TransactionID: tx.ID,
		Type:          string(tx.Type),
		Status:        string(tx.Status),
		Description:   tx.Description,
		CreatedAt:     tx.CreatedAt,
	})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid JSON payload")
		return false
	}
	return true
}

func (h *Handler) writeDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidAmount):
		writeError(w, http.StatusBadRequest, "INVALID_AMOUNT", err.Error())
	case errors.Is(err, domain.ErrSameAccount):
		writeError(w, http.StatusBadRequest, "SAME_ACCOUNT", err.Error())
	case errors.Is(err, domain.ErrCurrencyMismatch):
		writeError(w, http.StatusBadRequest, "CURRENCY_MISMATCH", err.Error())
	case errors.Is(err, domain.ErrAmountOverflow):
		writeError(w, http.StatusBadRequest, "AMOUNT_OVERFLOW", err.Error())
	case errors.Is(err, domain.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	case errors.Is(err, domain.ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", err.Error())
	case errors.Is(err, domain.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", err.Error())
	case errors.Is(err, domain.ErrForbidden):
		writeError(w, http.StatusForbidden, "FORBIDDEN", err.Error())
	case errors.Is(err, domain.ErrAccountNotFound):
		writeError(w, http.StatusNotFound, "ACCOUNT_NOT_FOUND", err.Error())
	case errors.Is(err, domain.ErrUserNotFound):
		writeError(w, http.StatusNotFound, "USER_NOT_FOUND", err.Error())
	case errors.Is(err, domain.ErrEmailAlreadyExists):
		writeError(w, http.StatusConflict, "EMAIL_ALREADY_EXISTS", err.Error())
	case errors.Is(err, domain.ErrAccountNotActive):
		writeError(w, http.StatusConflict, "ACCOUNT_NOT_ACTIVE", err.Error())
	case errors.Is(err, domain.ErrAccountLimitReached):
		writeError(w, http.StatusConflict, "ACCOUNT_LIMIT_REACHED", err.Error())
	case errors.Is(err, domain.ErrInsufficientFunds):
		writeError(w, http.StatusConflict, "INSUFFICIENT_FUNDS", err.Error())
	case errors.Is(err, domain.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
	case errors.Is(err, domain.ErrIdempotencyInProgress):
		writeError(w, http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", err.Error())
	case errors.Is(err, domain.ErrDeadlock):
		writeError(w, http.StatusServiceUnavailable, "DEADLOCK_RETRY_EXHAUSTED", "temporary transaction conflict, please retry")
	case errors.Is(err, domain.ErrNotImplemented):
		writeError(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, dto.ErrorResponse{
		Code:    code,
		Message: message,
	})
}
