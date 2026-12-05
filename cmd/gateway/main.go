// Command gateway is the Allowance spending gateway.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/db/migrations"
	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/wallet"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := owners.NewTokens(cfg.JWTKey, clock.System{})
	if err != nil {
		return err
	}
	replies, err := wallet.NewKeystore(cfg.MasterKey, "idempotency replies")
	if err != nil {
		return err
	}
	wallets, err := wallet.NewKeystore(cfg.MasterKey, "wallet keys")
	if err != nil {
		return err
	}
	owners.WarmUp()
	pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open database pool: %w", err)
	}
	defer pool.Close()
	// The pool connects lazily, so this is the first call that needs the database: the gateway exits if it
	// cannot reach or migrate it, and `make up` then fails.
	migrateCtx, cancelMigrate := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelMigrate()
	if err := migrations.Up(migrateCtx, pool); err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.HTTPHost, strconv.Itoa(cfg.HTTPPort)),
		Handler:           api.NewRouter(api.Deps{Ready: pool, Pool: pool, Tokens: tokens, FingerprintKey: api.DeriveFingerprintKey(cfg.JWTKey), Replies: replies, Wallets: wallets}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("gateway listening", "addr", srv.Addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("gateway shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
