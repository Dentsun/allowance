package fake_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer/fake"
)

func send(t *testing.T, srv *httptest.Server, method, path, bearer string, in any, out any) int {
	t.Helper()
	var body bytes.Buffer
	if in != nil {
		_ = json.NewEncoder(&body).Encode(in)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, &body)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Idempotency-Key", "k-1")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

type pair struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AccountID    string `json:"account_id"`
}

func newOwner(t *testing.T, srv *httptest.Server, cents int64) pair {
	t.Helper()
	var p pair
	if status := send(t, srv, http.MethodPost, "/fake/v1/owners", "", map[string]int64{"amount_minor": cents}, &p); status != http.StatusCreated {
		t.Fatalf("create owner = %d", status)
	}
	return p
}

func tokenFor(t *testing.T, srv *httptest.Server, p pair) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/oauth/token", bytes.NewBufferString("grant_type=client_credentials"))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(p.ClientID, p.ClientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	return resp.StatusCode, tok.AccessToken
}

func TestFakeServer_RevokedTokenIsRefusedAtOnce(t *testing.T) {
	srv := httptest.NewServer(fake.New(clock.NewFake(now)).Handler())
	defer srv.Close()
	p := newOwner(t, srv, 0)
	status, tok := tokenFor(t, srv, p)
	if status != http.StatusOK || tok == "" {
		t.Fatalf("token = %d", status)
	}
	if status := send(t, srv, http.MethodGet, "/v1/me", tok, nil, nil); status != http.StatusOK {
		t.Fatalf("GET /v1/me = %d before revoking", status)
	}
	if status := send(t, srv, http.MethodPost, "/fake/v1/clients/"+p.ClientID+"/revoke", "", nil, nil); status != http.StatusNoContent {
		t.Fatalf("revoke = %d", status)
	}
	if status := send(t, srv, http.MethodGet, "/v1/me", tok, nil, nil); status != http.StatusUnauthorized {
		t.Errorf("GET /v1/me with a token issued before the revoke = %d, want 401", status)
	}
	if status, _ := tokenFor(t, srv, p); status != http.StatusUnauthorized {
		t.Errorf("new token for a revoked client = %d, want 401", status)
	}
}

func TestFakeServer_HooksCreateFundAndReadBack(t *testing.T) {
	srv := httptest.NewServer(fake.New(clock.NewFake(now)).Handler())
	defer srv.Close()
	p := newOwner(t, srv, 10_000)
	if status := send(t, srv, http.MethodPost, "/fake/v1/accounts/"+p.AccountID+"/fund", "", map[string]int64{"amount_minor": 500}, nil); status != http.StatusNoContent {
		t.Fatalf("fund = %d", status)
	}
	var acct struct {
		AvailableMinor int64 `json:"available_minor"`
	}
	if send(t, srv, http.MethodGet, "/fake/v1/accounts/"+p.AccountID, "", nil, &acct); acct.AvailableMinor != 10_500 {
		t.Fatalf("available = %d, want 10500", acct.AvailableMinor)
	}

	_, tok := tokenFor(t, srv, p)
	create := map[string]any{"name": "A", "reference": "gw-1", "per_txn_limit_minor": 1, "daily_limit_minor": 1, "opening_allocation_minor": 2_000}
	if status := send(t, srv, http.MethodPost, "/v1/accounts/"+p.AccountID+"/sub-accounts", tok, create, nil); status != http.StatusCreated {
		t.Fatalf("create sub-account = %d", status)
	}
	var agent struct {
		ID             string `json:"id"`
		Status         string `json:"status"`
		AvailableMinor int64  `json:"available_minor"`
		PerTxn         int64  `json:"per_txn_limit_minor"`
	}
	if send(t, srv, http.MethodGet, "/fake/v1/accounts/"+p.AccountID+"/agents/gw-1", "", nil, &agent); agent.ID == "" ||
		agent.Status != "active" || agent.AvailableMinor != 2_000 || agent.PerTxn != 1 {
		t.Fatalf("agent = %+v, want active with 2000 and a 1-cent cap", agent)
	}
	if status := send(t, srv, http.MethodPut, "/fake/v1/accounts/"+p.AccountID+"/agents/gw-1/outcome", "", map[string]string{"outcome": "not_permitted"}, nil); status != http.StatusNoContent {
		t.Fatalf("set outcome = %d", status)
	}
	var card struct{ Number string }
	if status := send(t, srv, http.MethodPost, "/v1/sub-accounts/"+agent.ID+"/card", tok, nil, &card); status != http.StatusCreated || card.Number != fake.CardNotPermitted {
		t.Fatalf("replace card = %d, want 201 with the code 57 card", status)
	}

	var second pair
	if status := send(t, srv, http.MethodPost, "/fake/v1/accounts/"+p.AccountID+"/pairs", "", nil, &second); status != http.StatusCreated ||
		second.AccountID != p.AccountID || second.ClientID == p.ClientID {
		t.Fatalf("new pair = %d %+v, want a second client on the same account", status, second.AccountID)
	}
	if status, _ := tokenFor(t, srv, second); status != http.StatusOK {
		t.Fatalf("token for the new pair = %d", status)
	}
}
