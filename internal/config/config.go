package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/joho/godotenv"
)

const (
	minJWTSecretLen   = 32
	minAdminAPIKeyLen = 32
	defaultJWTTTL     = 24 * time.Hour
)

// Config holds application startup settings.
type Config struct {
	HTTPAddr        string
	DatabaseURL     string
	JWTSecret       string
	JWTTTL          time.Duration
	AdminAPIKey     string
	ShutdownTimeout time.Duration
}

// Load reads settings from .env (if present) and environment variables.
func Load() (*Config, error) {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("load .env file: %w", err)
	}

	jwtTTL := defaultJWTTTL
	if rawTTL := os.Getenv("JWT_TTL"); rawTTL != "" {
		parsed, err := time.ParseDuration(rawTTL)
		if err != nil || parsed <= 0 {
			return nil, errors.New("JWT_TTL must be a positive duration (e.g. 24h, 30m)")
		}
		jwtTTL = parsed
	}

	cfg := &Config{
		HTTPAddr:        getEnv("HTTP_ADDR", ":8080"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		JWTSecret:       os.Getenv("JWT_SECRET"),
		JWTTTL:          jwtTTL,
		AdminAPIKey:     os.Getenv("ADMIN_API_KEY"),
		ShutdownTimeout: 5 * time.Second,
	}

	if cfg.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	if len(cfg.JWTSecret) < minJWTSecretLen {
		return nil, fmt.Errorf("JWT_SECRET must be at least %d bytes long", minJWTSecretLen)
	}
	if len(cfg.AdminAPIKey) < minAdminAPIKeyLen {
		return nil, fmt.Errorf("ADMIN_API_KEY must be at least %d bytes long", minAdminAPIKeyLen)
	}

	return cfg, nil
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}
