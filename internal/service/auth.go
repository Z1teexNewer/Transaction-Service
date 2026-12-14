package service

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"transaction-service/internal/domain"
	"transaction-service/internal/repository"
)

const (
	minPasswordBytes = 8
	maxPasswordBytes = 72
	maxUsernameRunes = 100
	maxEmailLen      = 255
)

// RegisterInput carries unvalidated registration data from the transport layer.
type RegisterInput struct {
	Username string
	Email    string
	Password string
}

// LoginInput carries credentials for user authentication.
type LoginInput struct {
	Email    string
	Password string
}

// AuthResult contains identity and access token returned after register or login.
type AuthResult struct {
	UserID      string
	AccessToken string
}

// AuthService manages user registration, credential verification, and JWT issuance/parsing.
type AuthService struct {
	repo      repository.AuthRepository
	jwtSecret []byte
	jwtTTL    time.Duration
	dummyHash []byte
}

// NewAuthService creates an AuthService with the given repository and JWT settings.
func NewAuthService(repo repository.AuthRepository, jwtSecret string, jwtTTL time.Duration) *AuthService {
	dummyHash, err := bcrypt.GenerateFromPassword([]byte("dummy-timing-equalizer-password"), bcrypt.DefaultCost)
	if err != nil {
		panic(fmt.Sprintf("generate dummy bcrypt hash: %v", err))
	}
	return &AuthService{
		repo:      repo,
		jwtSecret: []byte(jwtSecret),
		jwtTTL:    jwtTTL,
		dummyHash: dummyHash,
	}
}

func (s *AuthService) Register(ctx context.Context, input RegisterInput) (*AuthResult, error) {
	username := strings.TrimSpace(input.Username)
	if username == "" || utf8.RuneCountInString(username) > maxUsernameRunes {
		return nil, fmt.Errorf("%w: username must be between 1 and %d characters", domain.ErrInvalidInput, maxUsernameRunes)
	}

	email, err := normalizeAndValidateEmail(input.Email)
	if err != nil {
		return nil, err
	}

	if len(input.Password) < minPasswordBytes || len(input.Password) > maxPasswordBytes {
		return nil, fmt.Errorf("%w: password must be between %d and %d bytes", domain.ErrInvalidInput, minPasswordBytes, maxPasswordBytes)
	}

	passhash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	user, err := s.repo.CreateUser(ctx, repository.CreateUserParams{
		Username: username,
		Email:    email,
		Passhash: string(passhash),
	})
	if err != nil {
		return nil, err
	}

	token, err := s.issueToken(user.ID)
	if err != nil {
		return nil, fmt.Errorf("issue access token: %w", err)
	}

	return &AuthResult{
		UserID:      user.ID,
		AccessToken: token,
	}, nil
}

func (s *AuthService) Login(ctx context.Context, input LoginInput) (*AuthResult, error) {
	email := strings.ToLower(strings.TrimSpace(input.Email))
	if email == "" || input.Password == "" || len(input.Password) > maxPasswordBytes {
		return nil, domain.ErrInvalidCredentials
	}

	user, err := s.repo.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			_ = bcrypt.CompareHashAndPassword(s.dummyHash, []byte(input.Password))
			return nil, domain.ErrInvalidCredentials
		}
		return nil, err
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.Passhash), []byte(input.Password)); err != nil {
		return nil, domain.ErrInvalidCredentials
	}

	token, err := s.issueToken(user.ID)
	if err != nil {
		return nil, fmt.Errorf("issue access token: %w", err)
	}

	return &AuthResult{
		UserID:      user.ID,
		AccessToken: token,
	}, nil
}

func (s *AuthService) ParseToken(tokenString string) (string, error) {
	claims := &jwt.RegisteredClaims{}
	token, err := jwt.ParseWithClaims(tokenString, claims, func(token *jwt.Token) (any, error) {
		hmacMethod, ok := token.Method.(*jwt.SigningMethodHMAC)
		if !ok || hmacMethod.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, domain.ErrUnauthorized
		}
		return s.jwtSecret, nil
	})
	if err != nil || !token.Valid {
		return "", domain.ErrUnauthorized
	}

	userID, err := uuid.Parse(strings.TrimSpace(claims.Subject))
	if err != nil {
		return "", domain.ErrUnauthorized
	}

	return userID.String(), nil
}

func (s *AuthService) issueToken(userID string) (string, error) {
	now := time.Now().UTC()
	claims := jwt.RegisteredClaims{
		Subject:   userID,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(s.jwtTTL)),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(s.jwtSecret)
}

func normalizeAndValidateEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > maxEmailLen {
		return "", fmt.Errorf("%w: invalid email", domain.ErrInvalidInput)
	}
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return "", fmt.Errorf("%w: invalid email", domain.ErrInvalidInput)
	}
	return email, nil
}
