// Command fakeissuer serves the in-memory fake issuer in the shape of Drizzle's accounts-api, with its test hooks
// under /fake/v1/ (ADR 0037). It is a test double for make test-e2e-shop3, never part of the gateway. Its state, the
// key pairs it hands out included, lives in memory only.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer/fake"
)

func main() {
	addr := os.Getenv("ALLOWANCE_FAKE_ISSUER_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8095"
	}
	mux := http.NewServeMux()
	mux.Handle("/", fake.New(clock.System{}).Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	slog.Info("fake issuer listening", "addr", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("fake issuer stopped", "error", err)
		os.Exit(1)
	}
}
