package service

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"transaction-service/internal/domain"
)

func TestTransactionCursorRoundTripAndValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	entryID := uuid.NewString()

	encoded, err := encodeTransactionCursor(now, entryID)
	if err != nil {
		t.Fatalf("encodeTransactionCursor failed: %v", err)
	}

	decoded, err := decodeTransactionCursor(encoded)
	if err != nil {
		t.Fatalf("decodeTransactionCursor failed: %v", err)
	}
	if !decoded.CreatedAt.Equal(now) || decoded.EntryID != entryID {
		t.Fatalf("cursor mismatch: got (%v, %s), want (%v, %s)", decoded.CreatedAt, decoded.EntryID, now, entryID)
	}

	for _, bad := range []string{"not-base64!!!", "e30", "eyJjcmVhdGVkX2F0IjoiYmFkIiwiZW50cnlfaWQiOiIxIn0"} {
		if _, err := decodeTransactionCursor(bad); !errors.Is(err, domain.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for cursor %q, got %v", bad, err)
		}
	}
}

func TestRequestHashDiffersBetweenTransferAndDeposit(t *testing.T) {
	accID := uuid.NewString()
	trHash, err := computeTransferRequestHash(TransferInput{
		FromAccountID: uuid.NewString(),
		ToAccountID:   accID,
		Amount:        1000,
	})
	if err != nil {
		t.Fatalf("computeTransferRequestHash: %v", err)
	}
	depHash, err := computeDepositRequestHash(DepositInput{
		ToAccountID: accID,
		Amount:      1000,
	})
	if err != nil {
		t.Fatalf("computeDepositRequestHash: %v", err)
	}
	if trHash == depHash {
		t.Fatalf("expected transfer and deposit request hashes to differ")
	}
}
