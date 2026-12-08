package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// countingDial is pgx's own dial with a count of every attempt, so a test can tell whether the reset reached Postgres.
func countingDial(n *atomic.Int32) pgconn.DialFunc {
	var d net.Dialer
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		n.Add(1)
		return d.DialContext(ctx, network, addr)
	}
}

// Nothing listens on port 1: a dial there fails, but the count still sees it.
const unreachableDB = "postgres://allowance:s3cret-pw@127.0.0.1:1/allowance_demo?sslmode=disable" //nolint:gosec // a test password for a port nothing listens on

func refusal(t *testing.T, wantInError string) {
	t.Helper()
	var dials atomic.Int32
	_, err := run(context.Background(), options{dial: countingDial(&dials)})
	if err == nil || !strings.Contains(err.Error(), wantInError) {
		t.Fatalf("run = %v, want a refusal naming %q", err, wantInError)
	}
	if strings.Contains(err.Error(), "s3cret-pw") {
		t.Errorf("the refusal repeats the database password: %v", err)
	}
	if n := dials.Load(); n != 0 {
		t.Errorf("the refusal opened %d database connections, want none", n)
	}
}

func TestReset_RefusesWithoutConfirmation_NoConnection(t *testing.T) {
	t.Setenv("ALLOWANCE_DATABASE_URL", unreachableDB)
	t.Setenv("ALLOWANCE_RESET_CONFIRM", "")
	t.Setenv("ALLOWANCE_GATEWAY_URL", "")
	refusal(t, "ALLOWANCE_RESET_CONFIRM")
}

func TestReset_RefusesWrongDatabaseName(t *testing.T) {
	t.Setenv("ALLOWANCE_GATEWAY_URL", "")
	for name, c := range map[string]struct{ url, confirm string }{
		"another database":          {unreachableDB, "allowance"},
		"the hosted name, local db": {strings.Replace(unreachableDB, "/allowance_demo", "/allowance", 1), "allowance_demo"},
		"no database in the url":    {"postgres://allowance:s3cret-pw@127.0.0.1:1/?sslmode=disable", "allowance_demo"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ALLOWANCE_DATABASE_URL", c.url)
			t.Setenv("ALLOWANCE_RESET_CONFIRM", c.confirm)
			refusal(t, "ALLOWANCE_RESET_CONFIRM")
		})
	}
	t.Run("no database url", func(t *testing.T) {
		t.Setenv("ALLOWANCE_DATABASE_URL", "")
		t.Setenv("ALLOWANCE_RESET_CONFIRM", "allowance_demo")
		refusal(t, "ALLOWANCE_DATABASE_URL")
	})
}

// Any reply from /readyz means a live gateway, even a 503 from one whose database is not ready; the reset stops before
// it connects, so nothing is swept or rebuilt.
func TestReset_RefusesWhileGatewayAnswers(t *testing.T) {
	t.Setenv("ALLOWANCE_DATABASE_URL", unreachableDB)
	t.Setenv("ALLOWANCE_RESET_CONFIRM", "allowance_demo")
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var asked atomic.Int32
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/readyz" {
					asked.Add(1)
				}
				w.WriteHeader(status)
			}))
			defer gw.Close()
			t.Setenv("ALLOWANCE_GATEWAY_URL", gw.URL)
			refusal(t, "gateway answers")
			if asked.Load() != 1 {
				t.Errorf("/readyz asked %d times, want 1", asked.Load())
			}
		})
	}
	for name, gw := range map[string]string{"unset": "", "not a URL": "gateway:8081", "no host": "http://"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ALLOWANCE_GATEWAY_URL", gw)
			refusal(t, "ALLOWANCE_GATEWAY_URL")
		})
	}
}
