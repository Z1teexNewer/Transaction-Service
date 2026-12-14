package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"transaction-service/internal/domain"
	"transaction-service/internal/repository"
)

type fakeAuthRepo struct {
	usersByEmail map[string]*domain.User
}

func newFakeAuthRepo() *fakeAuthRepo {
	return &fakeAuthRepo{usersByEmail: make(map[string]*domain.User)}
}

func (f *fakeAuthRepo) CreateUser(_ context.Context, params repository.CreateUserParams) (*domain.User, error) {
	if _, exists := f.usersByEmail[params.Email]; exists {
		return nil, domain.ErrEmailAlreadyExists
	}
	userID := uuid.NewString()
	user := &domain.User{
		ID:       userID,
		Username: params.Username,
		Email:    params.Email,
		Passhash: params.Passhash,
	}
	f.usersByEmail[params.Email] = user
	return user, nil
}

func (f *fakeAuthRepo) GetUserByEmail(_ context.Context, email string) (*domain.User, error) {
	u, ok := f.usersByEmail[email]
	if !ok {
		return nil, domain.ErrUserNotFound
	}
	return u, nil
}

const testJWTSecret = "0123456789abcdef0123456789abcdef"

func TestAuthService_RegisterLoginAndParseToken(t *testing.T) {
	repo := newFakeAuthRepo()
	svc := NewAuthService(repo, testJWTSecret, time.Hour)

	reg, err := svc.Register(context.Background(), RegisterInput{
		Username: "  Alice  ",
		Email:    "  Alice@Example.COM ",
		Password: "strongpassword123",
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if reg.UserID == "" || reg.AccessToken == "" {
		t.Fatalf("expected non-empty user_id and access_token; got %+v", reg)
	}
	if _, ok := repo.usersByEmail["alice@example.com"]; !ok {
		t.Fatalf("expected email to be normalized to lowercase")
	}

	parsedUserID, err := svc.ParseToken(reg.AccessToken)
	if err != nil {
		t.Fatalf("ParseToken failed: %v", err)
	}
	if parsedUserID != reg.UserID {
		t.Fatalf("expected user_id %s, got %s", reg.UserID, parsedUserID)
	}

	// Duplicate email (case-insensitive)
	_, err = svc.Register(context.Background(), RegisterInput{
		Username: "Alice2",
		Email:    "ALICE@example.com",
		Password: "strongpassword123",
	})
	if !errors.Is(err, domain.ErrEmailAlreadyExists) {
		t.Fatalf("expected ErrEmailAlreadyExists, got %v", err)
	}

	// Login success
	loginRes, err := svc.Login(context.Background(), LoginInput{
		Email:    "ALICE@Example.com",
		Password: "strongpassword123",
	})
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if loginRes.UserID != reg.UserID || loginRes.AccessToken == "" {
		t.Fatalf("unexpected login result: %+v", loginRes)
	}

	// Anti-enumeration: unknown email and wrong password return the same error.
	_, errWrongPass := svc.Login(context.Background(), LoginInput{
		Email:    "alice@example.com",
		Password: "wrongpassword",
	})
	_, errUnknownEmail := svc.Login(context.Background(), LoginInput{
		Email:    "nobody@example.com",
		Password: "strongpassword123",
	})
	if !errors.Is(errWrongPass, domain.ErrInvalidCredentials) || !errors.Is(errUnknownEmail, domain.ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials for both, got wrongPass=%v unknownEmail=%v", errWrongPass, errUnknownEmail)
	}
}

func TestAuthService_PasswordAndTokenEdgeCases(t *testing.T) {
	svc := NewAuthService(newFakeAuthRepo(), testJWTSecret, time.Hour)

	// Password > 72 bytes rejected
	_, err := svc.Register(context.Background(), RegisterInput{
		Username: "Bob",
		Email:    "bob@example.com",
		Password: strings.Repeat("a", 73),
	})
	if !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for >72-byte password, got %v", err)
	}

	// alg=none token rejected
	noneToken, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.RegisteredClaims{
		Subject:   uuid.NewString(),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("sign none token: %v", err)
	}
	if _, err := svc.ParseToken(noneToken); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for alg=none, got %v", err)
	}

	// HS512 token rejected (only HS256 accepted)
	hs512Token, err := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.RegisteredClaims{
		Subject:   uuid.NewString(),
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatalf("sign hs512 token: %v", err)
	}
	if _, err := svc.ParseToken(hs512Token); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for HS512, got %v", err)
	}
}
