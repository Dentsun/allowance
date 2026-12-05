// Package migrations holds the schema files and applies them.
package migrations

import (
	"context"
	"embed"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// A second start waits up to lockPeriodSeconds * lockAttempts (30 s) for the first to finish migrating.
const (
	lockPeriodSeconds = 1
	lockAttempts      = 30
)

// FS holds the migration files, embedded so the binary migrates itself.
//
//go:embed *.sql
var FS embed.FS

// Up applies every pending migration. On a migrated database it does nothing.
// It holds goose's Postgres session advisory lock, so two starts on one database apply each migration once.
func Up(ctx context.Context, pool *pgxpool.Pool) error {
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(lockPeriodSeconds, lockAttempts))
	if err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, FS, goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	return nil
}
