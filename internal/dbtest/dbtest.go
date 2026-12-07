//go:build integration

// Package dbtest gives each integration test its own migrated database on one shared Postgres container.
package dbtest

import (
	"context"
	"fmt"
	neturl "net/url"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Dentsun/allowance/db/migrations"
)

// Keep equal to the image in deploy/compose/compose.yml.
const postgresImage = "postgres:18.7-trixie"

const templateDB = "allowance"

var (
	startOnce sync.Once
	startErr  error
	baseURL   string

	createMu sync.Mutex
	counter  int
)

// start runs one container per test binary; testcontainers' reaper removes it when the binary exits.
func start() {
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, postgresImage,
		tcpostgres.WithUsername("allowance"),
		tcpostgres.WithPassword("allowance"),
		tcpostgres.WithDatabase(templateDB),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		startErr = err
		return
	}
	baseURL, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		startErr = err
		return
	}
	pool, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		startErr = err
		return
	}
	defer pool.Close()
	startErr = migrations.Up(ctx, pool)
}

// New returns a pool on a freshly migrated database that belongs to the calling test.
func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return open(t, URL(t))
}

// NewLimited is New with the pool capped at maxConns connections.
func NewLimited(t *testing.T, maxConns int) *pgxpool.Pool {
	t.Helper()
	return open(t, fmt.Sprintf("%s&pool_max_conns=%d", URL(t), maxConns))
}

func open(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Count runs a query that selects one integer, such as a count(*), and fails the test on an error.
func Count(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// URL returns the connection string of a new migrated database, for tests that open their own pools.
func URL(t *testing.T) string {
	t.Helper()
	startOnce.Do(start)
	if startErr != nil {
		t.Fatalf("start test database: %v", startErr)
	}
	ctx := context.Background()

	// A template database must have no other connections while it is copied.
	createMu.Lock()
	defer createMu.Unlock()
	counter++
	name := fmt.Sprintf("t%d", counter)
	adminCfg, err := pgx.ParseConfig(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	adminCfg.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, fmt.Sprintf("create database %s template %s", name, templateDB)); err != nil {
		t.Fatal(err)
	}

	u, err := neturl.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}
