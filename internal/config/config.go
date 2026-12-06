// Package config loads the gateway's settings from ALLOWANCE_ environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	minJWTKeyLen    = 32
	minMasterKeyLen = 32
)

// Config holds what the gateway needs to start. Defaults match deploy/compose/compose.yml.
type Config struct {
	// DatabaseURL carries a password: it is never printed, logged or put in an error.
	DatabaseURL string
	HTTPHost    string
	HTTPPort    int
	// JWTKey signs owner session tokens and keys the idempotency fingerprint: it is never printed, logged or put in an error.
	JWTKey []byte
	// MasterKey seals wallet keys and stored idempotency replies: it is never printed, logged or put in an error.
	MasterKey []byte
}

// Load reads ALLOWANCE_DATABASE_URL, ALLOWANCE_HTTP_HOST and ALLOWANCE_HTTP_PORT; empty or unset means the default.
// ALLOWANCE_JWT_KEY and ALLOWANCE_MASTER_KEY have no default and must hold at least 32 bytes.
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL: env("ALLOWANCE_DATABASE_URL", "postgres://allowance:allowance@localhost:5433/allowance?sslmode=disable"),
		HTTPHost:    env("ALLOWANCE_HTTP_HOST", "127.0.0.1"),
	}
	// The parser's own error can repeat the URL, password included, so it is dropped.
	if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
		return Config{}, errors.New("config: ALLOWANCE_DATABASE_URL is not a valid PostgreSQL URL")
	}
	port, err := strconv.Atoi(env("ALLOWANCE_HTTP_PORT", "8081"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, fmt.Errorf("config: ALLOWANCE_HTTP_PORT must be 1-65535, got %q", os.Getenv("ALLOWANCE_HTTP_PORT"))
	}
	cfg.HTTPPort = port
	key := os.Getenv("ALLOWANCE_JWT_KEY")
	if len(key) < minJWTKeyLen {
		return Config{}, fmt.Errorf("config: ALLOWANCE_JWT_KEY is required and must be at least %d bytes", minJWTKeyLen)
	}
	cfg.JWTKey = []byte(key)
	master := os.Getenv("ALLOWANCE_MASTER_KEY")
	if len(master) < minMasterKeyLen {
		return Config{}, fmt.Errorf("config: ALLOWANCE_MASTER_KEY is required and must be at least %d bytes", minMasterKeyLen)
	}
	cfg.MasterKey = []byte(master)
	return cfg, nil
}

// String redacts the database URL so formatting a Config never leaks the password.
func (c Config) String() string {
	return fmt.Sprintf("config.Config{database_url=<redacted> jwt_key=<redacted> master_key=<redacted> http_port=%d}", c.HTTPPort)
}

// GoString makes %#v redact too.
func (c Config) GoString() string { return c.String() }

// LogValue makes slog redact the URL instead of encoding the struct.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(slog.String("database_url", "<redacted>"), slog.String("jwt_key", "<redacted>"), slog.String("master_key", "<redacted>"), slog.Int("http_port", c.HTTPPort))
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
