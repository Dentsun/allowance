package drizzle_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
)

var now = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

const (
	clientID     = "client-1"
	clientSecret = "fake-secret-for-the-test-only"
	accountID    = "11111111-1111-1111-1111-111111111111"
)

// stub stands in for Drizzle's accounts-api: the three routes the connection uses. Tests add more routes to mux.
type stub struct {
	tokens   atomic.Int32
	scope    string
	expires  int
	accounts []string
	meStatus int
	secret   string
	// rejectTokens makes the bearer routes answer 401, as for a revoked client whose token is still cached.
	rejectTokens atomic.Bool
	srv          *httptest.Server
	mux          *http.ServeMux

	mu sync.Mutex
	// bearers is the Authorization header of every call to /v1/me and /v1/accounts/{id}, in order.
	bearers []string
}

func (s *stub) sawBearer(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bearers = append(s.bearers, r.Header.Get("Authorization"))
}

func newStub(t *testing.T) *stub {
	t.Helper()
	s := &stub{scope: "sub-accounts", expires: 900, accounts: []string{accountID}, meStatus: http.StatusOK, secret: clientSecret}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		s.tokens.Add(1)
		id, secret, ok := r.BasicAuth()
		if !ok || id != clientID || secret != s.secret {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"reason": "invalid_client", "message": "no"})
			return
		}
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.PostFormValue("grant_type") != "client_credentials" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"reason": "invalid_request"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": fmt.Sprintf("token-%d", s.tokens.Load()), "token_type": "Bearer", "expires_in": s.expires, "scope": s.scope,
		})
	})
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		s.sawBearer(r)
		if s.rejectTokens.Load() || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer token-") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"reason": "unauthorized"})
			return
		}
		if s.meStatus != http.StatusOK {
			writeJSON(w, s.meStatus, map[string]string{"reason": "x"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"customer_id": "c", "account_ids": s.accounts, "client_id": clientID, "scopes": []string{"sub-accounts"}})
	})
	mux.HandleFunc("GET /v1/accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.sawBearer(r)
		if s.rejectTokens.Load() || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer token-") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"reason": "unauthorized"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "available_minor": 12345})
	})
	s.mux = mux
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *stub) conn() issuer.Connection {
	return issuer.Connection{BaseURL: s.srv.URL, ClientID: clientID, Secret: clientSecret, AccountID: accountID}
}

func TestVerify_ReturnsTheSingleAccount(t *testing.T) {
	s := newStub(t)
	c := drizzle.New(clock.NewFake(now))
	got, err := c.Verify(context.Background(), s.conn())
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != accountID {
		t.Fatalf("account %q, want %q", got.ID, accountID)
	}
}

func TestVerify_WrongSecret_IsBroken_B21(t *testing.T) {
	s := newStub(t)
	conn := s.conn()
	conn.Secret = "another-fake-secret"
	_, err := drizzle.New(clock.NewFake(now)).Verify(context.Background(), conn)
	if !errors.Is(err, issuer.ErrBroken) {
		t.Fatalf("got %v, want ErrBroken", err)
	}
	if strings.Contains(err.Error(), conn.Secret) {
		t.Fatal("the error holds the secret")
	}
}

func TestVerify_ScopeIsReadAsAWord(t *testing.T) {
	for _, scope := range []string{"", "sub-accounts_read", "read", "xsub-accounts", "sub", "accounts"} {
		s := newStub(t)
		s.scope = scope
		_, err := drizzle.New(clock.NewFake(now)).Verify(context.Background(), s.conn())
		if !errors.Is(err, issuer.ErrMissingScope) {
			t.Errorf("scope %q: got %v, want ErrMissingScope", scope, err)
		}
	}
	s := newStub(t)
	s.scope = "read sub-accounts"
	if _, err := drizzle.New(clock.NewFake(now)).Verify(context.Background(), s.conn()); err != nil {
		t.Fatalf("scope with two words: %v", err)
	}
}

// ADR 0047: a pair made before Drizzle's rename carries the old agents scope. The check refuses it with the fixed
// sentence alone, so the connection checker marks it broken and the owner links a new pair.
func TestLink_OldScopeClient_Broken(t *testing.T) {
	s := newStub(t)
	s.scope = "agents"
	c := drizzle.New(clock.NewFake(now))
	_, verifyErr := c.Verify(context.Background(), s.conn())
	_, accountErr := c.Account(context.Background(), s.conn())
	for _, err := range []error{verifyErr, accountErr} {
		if !errors.Is(err, issuer.ErrMissingScope) || err.Error() != issuer.ErrMissingScope.Error() {
			t.Fatalf("got %v, want exactly %q", err, issuer.ErrMissingScope)
		}
	}
	if !strings.Contains(issuer.ErrMissingScope.Error(), "sub-accounts") {
		t.Fatalf("%q does not name the sub-accounts scope", issuer.ErrMissingScope)
	}
}

func TestVerify_MeAnswers(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		accounts []string
		want     error
	}{
		{"revoked between the calls", http.StatusUnauthorized, nil, issuer.ErrBroken},
		{"forbidden", http.StatusForbidden, nil, issuer.ErrMissingScope},
		{"server error", http.StatusInternalServerError, nil, issuer.ErrUnavailable},
		{"no account", http.StatusOK, []string{}, issuer.ErrNoSingleAccount},
		{"two accounts", http.StatusOK, []string{"a", "b"}, issuer.ErrNoSingleAccount},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStub(t)
			s.meStatus, s.accounts = tc.status, tc.accounts
			_, err := drizzle.New(clock.NewFake(now)).Verify(context.Background(), s.conn())
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestVerify_TokenServerDown_IsUnavailable(t *testing.T) {
	s := newStub(t)
	conn := s.conn()
	s.srv.Close()
	_, err := drizzle.New(clock.NewFake(now)).Verify(context.Background(), conn)
	if !errors.Is(err, issuer.ErrUnavailable) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
}

func TestVerify_FollowsNoRedirect(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // a test server redirecting to another test server
	}))
	defer redirector.Close()
	conn := issuer.Connection{BaseURL: redirector.URL, ClientID: clientID, Secret: clientSecret}
	_, err := drizzle.New(clock.NewFake(now)).Verify(context.Background(), conn)
	if err == nil || hits.Load() != 0 {
		t.Fatalf("err %v, %d requests reached the redirect target", err, hits.Load())
	}
}

func TestAccount_TokenReusedUntilAMinuteBeforeExpiry(t *testing.T) {
	s := newStub(t)
	clk := clock.NewFake(now)
	c := drizzle.New(clk)
	read := func() issuer.IssuerAccount {
		t.Helper()
		got, err := c.Account(context.Background(), s.conn())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := read(); got.ID != accountID || got.AvailableMicros != 123_450_000 {
		t.Fatalf("account %+v", got)
	}
	read()
	clk.Advance(839 * time.Second) // 15 minutes less 61 seconds
	read()
	if n := s.tokens.Load(); n != 1 {
		t.Fatalf("%d token requests before the refresh window, want 1", n)
	}
	clk.Advance(2 * time.Second) // 59 seconds left
	read()
	read()
	if n := s.tokens.Load(); n != 2 {
		t.Fatalf("%d token requests after the refresh window, want 2", n)
	}
}

func TestAccount_NewSecretDoesNotReuseTheOldToken(t *testing.T) {
	s := newStub(t)
	c := drizzle.New(clock.NewFake(now))
	if _, err := c.Account(context.Background(), s.conn()); err != nil {
		t.Fatal(err)
	}
	conn := s.conn()
	conn.Secret = "rotated-fake-secret"
	s.secret = conn.Secret
	if _, err := c.Account(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	if n := s.tokens.Load(); n != 2 {
		t.Fatalf("%d token requests, want 2", n)
	}
}

func TestVerify_UsesAFreshTokenEveryTime_B21(t *testing.T) {
	s := newStub(t)
	c := drizzle.New(clock.NewFake(now))
	for range 3 {
		if _, err := c.Verify(context.Background(), s.conn()); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.tokens.Load(); n != 3 {
		t.Fatalf("%d token requests for 3 verifies, want 3: a cached token would hide a revoked client", n)
	}
}

func TestAccount_Unauthorised_DropsTheCachedToken(t *testing.T) {
	s := newStub(t)
	c := drizzle.New(clock.NewFake(now))
	if _, err := c.Account(context.Background(), s.conn()); err != nil {
		t.Fatal(err)
	}
	s.rejectTokens.Store(true)
	if _, err := c.Account(context.Background(), s.conn()); !errors.Is(err, issuer.ErrBroken) {
		t.Fatalf("got %v, want ErrBroken", err)
	}
	s.rejectTokens.Store(false)
	if _, err := c.Account(context.Background(), s.conn()); err != nil {
		t.Fatal(err)
	}
	if n := s.tokens.Load(); n != 2 {
		t.Fatalf("%d token requests, want 2: the rejected token must not be reused", n)
	}
}
