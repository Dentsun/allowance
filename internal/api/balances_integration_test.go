//go:build integration

package api_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

func (e *env) balances(token string, agent uuid.UUID) (*http.Response, api.Balances) {
	e.t.Helper()
	rec := e.call(http.MethodGet, "/v1/agents/"+agent.String()+"/balances", token, "", "")
	var b api.Balances
	if rec.Code == http.StatusOK {
		decode(e.t, rec, &b)
	}
	return rec.Result(), b
}

func TestBalances_WalletAndCard(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("bal@example.com", 100)
	agent := e.onboarded(token, "25.00")

	res, b := e.balances(token, agent)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	if b.Wallet.Available != "12.50" || b.Wallet.Reserved != "0.00" || b.Wallet.Currency != "USDC" {
		t.Errorf("wallet = %+v, want 12.50 available, nothing reserved, USDC", b.Wallet)
	}
	if !b.Card.Connected || b.Card.Status == nil || *b.Card.Status != "active" || b.Card.Available == nil || *b.Card.Available != "25.00" || b.Card.Held == nil || *b.Card.Held != "0.00" {
		t.Errorf("card = %+v, want connected, active, 25.00 available and nothing held", b.Card)
	}
}

func TestBalances_NoCard(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("nocard@example.com")
	a := e.mustCreateAgent(token)

	_, b := e.balances(token, a.Id)
	if b.Card.Connected || b.Card.Available != nil || b.Wallet.Available != "12.50" {
		t.Errorf("balances = %+v, want the wallet only", b)
	}
}

func TestBalances_HungWallet_503WithinTheBound(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("hung@example.com")
	a := e.mustCreateAgent(token)
	e.reader.Timeout = 100 * time.Millisecond
	e.wallet.set(func(w *fakeWallet) { w.hang = true })

	start := time.Now()
	res, _ := e.balances(token, a.Id)
	if res.StatusCode != http.StatusServiceUnavailable || time.Since(start) > 3*time.Second {
		t.Errorf("status %d after %v, want 503 within the bound", res.StatusCode, time.Since(start))
	}
	e.wallet.set(func(w *fakeWallet) { w.hang, w.err = false, errors.New("rpc down") })
	if res, _ := e.balances(token, a.Id); res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a failing chain read: status %d, want 503", res.StatusCode)
	}
}

func TestBalances_OtherOwner404(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("owner@example.com")
	a := e.mustCreateAgent(token)
	other := e.signUpToken("other@example.com")

	if res, _ := e.balances(other, a.Id); res.StatusCode != http.StatusNotFound {
		t.Errorf("another owner's agent: status %d, want 404", res.StatusCode)
	}
	if res, _ := e.balances("", a.Id); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", res.StatusCode)
	}
}
