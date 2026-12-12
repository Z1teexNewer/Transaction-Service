package transport

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"transaction-service/internal/domain"
	"transaction-service/internal/service"
	"transaction-service/internal/transport/dto"
)

const maxRequestBodyBytes int64 = 1 << 20 // 1 MiB

// Handler exposes HTTP endpoints and delegates business operations to LedgerService.
type Handler struct {
	ledger *service.LedgerService
}

// NewHandler creates an HTTP Handler wired to the given LedgerService.
func NewHandler(ledger *service.LedgerService) *Handler {
	return &Handler{ledger: ledger}
}

// Routes builds the HTTP router for the service.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("POST /api/v1/transfers", h.handleTransfer)
	return mux
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := h.ledger.HealthCheck(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleTransfer(w http.ResponseWriter, r *http.Request) {
	// Temporary test auth header until JWT/session middleware is implemented.
	rawUserID := strings.TrimSpace(r.Header.Get("X-User-ID"))
	if rawUserID == "" {
		writeError(w, http.StatusUnauthorized, "X-User-ID header is required")
		return
	}
	userID, err := uuid.Parse(rawUserID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "X-User-ID must be a valid UUID")
		return
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "Idempotency-Key header is required")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)

	var req dto.TransferRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	fromAccountID, err := uuid.Parse(strings.TrimSpace(req.FromAccountID))
	if err != nil {
		writeError(w, http.StatusBadRequest, "from_account_id must be a valid UUID")
		return
	}
	toAccountID, err := uuid.Parse(strings.TrimSpace(req.ToAccountID))
	if err != nil {
		writeError(w, http.StatusBadRequest, "to_account_id must be a valid UUID")
		return
	}

	tx, err := h.ledger.Transfer(r.Context(), service.TransferInput{
		UserID:         userID.String(),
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

func (h *Handler) writeDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidAmount),
		errors.Is(err, domain.ErrSameAccount),
		errors.Is(err, domain.ErrCurrencyMismatch),
		errors.Is(err, domain.ErrInvalidInput),
		errors.Is(err, domain.ErrAmountOverflow):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrAccountNotFound),
		errors.Is(err, domain.ErrUserNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrAccountNotActive),
		errors.Is(err, domain.ErrInsufficientFunds),
		errors.Is(err, domain.ErrIdempotencyConflict),
		errors.Is(err, domain.ErrIdempotencyInProgress):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrDeadlock):
		writeError(w, http.StatusServiceUnavailable, "temporary transaction conflict, please retry")
	case errors.Is(err, domain.ErrNotImplemented):
		writeError(w, http.StatusNotImplemented, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, dto.ErrorResponse{Error: message})
}
