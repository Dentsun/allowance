package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/api"
)

type fakePinger func(context.Context) error

func (f fakePinger) Ping(ctx context.Context) error { return f(ctx) }

func get(t *testing.T, p api.Pinger, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	api.NewRouter(api.Deps{Ready: p}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestHealthzOKWithoutDatabase(t *testing.T) {
	rec := get(t, fakePinger(func(context.Context) error { return errors.New("down") }), "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"ok"}` {
		t.Errorf("body = %s", got)
	}
}

func TestReadyzOKWhenDatabaseAnswers(t *testing.T) {
	rec := get(t, fakePinger(func(context.Context) error { return nil }), "/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"ok"}` {
		t.Errorf("body = %s", got)
	}
}

func TestReadyzUnavailableWhenDatabaseFails(t *testing.T) {
	rec := get(t, fakePinger(func(context.Context) error { return errors.New("dial tcp: secret-detail") }), "/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	body := rec.Body.String()
	if got := strings.TrimSpace(body); got != `{"reason":"database_unavailable"}` {
		t.Errorf("body = %s", got)
	}
	if strings.Contains(body, "secret-detail") {
		t.Errorf("body leaks the ping error: %s", body)
	}
}

func TestReadyzGivesUpAfterTimeout(t *testing.T) {
	blocked := fakePinger(func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
			return errors.New("no deadline")
		}
	})
	start := time.Now()
	rec := get(t, blocked, "/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Errorf("took %s, want under 3s", elapsed)
	}
}
