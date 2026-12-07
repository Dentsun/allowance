//go:build smoke

package drizzle_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/issuer/drizzle/operator"
	"github.com/Dentsun/allowance/internal/issuer/issuertest"
)

// TestDrizzle_PassesSuite runs the issuer suite against a running Drizzle (make smoke). Each subtest is a fresh
// customer with one API client, reached through a test proxy that can play an outage. The scope-less pair is the same
// client behind a second proxy that strips the scope from the token reply, since Drizzle cannot make a client without
// it. The adapter runs on a fake clock, so Revoke can move it past the life of a token Drizzle still honours (ADR 0037).
func TestDrizzle_PassesSuite(t *testing.T) {
	accounts, ctl := os.Getenv("ALLOWANCE_DRIZZLE_URL"), os.Getenv("DRIZZLECTL")
	if accounts == "" || ctl == "" {
		t.Fatal("ALLOWANCE_DRIZZLE_URL and DRIZZLECTL must be set: run make smoke")
	}
	target, err := url.Parse(accounts)
	if err != nil {
		t.Fatal(err)
	}
	op := operator.New(accounts, ctl)
	issuertest.Run(t, func(t *testing.T) issuertest.Env {
		ctx := t.Context()
		customer, err := op.SignUp(ctx, "allowance-smoke-"+uuid.NewString()+"@example.com", uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		id, secret, err := customer.NewAPIClient(ctx, "allowance smoke suite")
		if err != nil {
			t.Fatal(err)
		}
		var down atomic.Bool
		clk := clock.NewFake(time.Now())
		conn := issuer.Connection{BaseURL: front(t, target, &down, nil).URL, ClientID: id, Secret: secret, AccountID: customer.AccountID}
		noScope := conn
		noScope.BaseURL = front(t, target, &down, withoutScope).URL
		return issuertest.Env{
			Issuer:  drizzle.New(clk),
			Conn:    conn,
			NoScope: noScope,
			Fund: func(micros int64) {
				if err := op.Fund(ctx, customer.AccountID, micros/10_000, "allowance-smoke-"+uuid.NewString()); err != nil {
					t.Fatal(err)
				}
			},
			Revoke: func() {
				if err := customer.RevokeAPIClient(ctx, id); err != nil {
					t.Fatal(err)
				}
				clk.Advance(15 * time.Minute) // past the life of any token Drizzle issued before the revoke
			},
			Outage: func() { down.Store(true) },
			Limits: func(t *testing.T, agentID string) (int64, int64, *time.Time) {
				a, err := customer.SubAccount(t.Context(), agentID)
				if err != nil {
					t.Fatal(err)
				}
				return a.PerTxnLimitMinor, a.DailyLimitMinor, a.ExpiresAt
			},
			CloseWithin: 90 * time.Second, // Drizzle's closing job runs once a minute
		}
	})
}

// front is a reverse proxy to accounts-api that answers 503 while down is set.
func front(t *testing.T, target *url.URL, down *atomic.Bool, modify func(*http.Response) error) *httptest.Server {
	t.Helper()
	rp := httputil.NewSingleHostReverseProxy(target) //nolint:gosec // a test proxy to the accounts-api URL the test was given
	rp.ModifyResponse = modify
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// withoutScope empties the scope of a token reply, as for a client Drizzle had issued without the sub-accounts scope.
func withoutScope(resp *http.Response) error {
	if resp.Request.URL.Path != "/v1/oauth/token" || resp.StatusCode != http.StatusOK {
		return nil
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return err
	}
	_ = resp.Body.Close()
	body["scope"] = ""
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
	return nil
}
