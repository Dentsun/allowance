//go:build integration

package api_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

func (e *env) balances(token string, agent uuid.UUID) (int, api.Balances) {
	e.t.Helper()
	rec := e.call(http.MethodGet, "/v1/agents/"+agent.String()+"/balances", token, "", "")
	var b api.Balances
	if rec.Code == http.StatusOK {
		decode(e.t, rec, &b)
	}
	return rec.Code, b
}

func TestBalances_WalletAndCard(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("bal@example.com", 100)
	agent := e.onboarded(token, "25.00")

	status, b := e.balances(token, agent)
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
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
	status, _ := e.balances(token, a.Id)
	if status != http.StatusServiceUnavailable || time.Since(start) > 3*time.Second {
		t.Errorf("status %d after %v, want 503 within the bound", status, time.Since(start))
	}
	e.wallet.set(func(w *fakeWallet) { w.hang, w.err = false, errors.New("rpc down") })
	if status, _ := e.balances(token, a.Id); status != http.StatusServiceUnavailable {
		t.Errorf("a failing chain read: status %d, want 503", status)
	}
}

func TestBalances_OtherOwner404(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("owner@example.com")
	a := e.mustCreateAgent(token)
	other := e.signUpToken("other@example.com")

	if status, _ := e.balances(other, a.Id); status != http.StatusNotFound {
		t.Errorf("another owner's agent: status %d, want 404", status)
	}
	if status, _ := e.balances("", a.Id); status != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", status)
	}
}

// The page's "left to spend today" reads the one daily counter both rails reserve against, for today's UTC date only.
func TestBalances_SpentTodayIsTheDailyCounter(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("spent@example.com")
	a := e.mustCreateAgent(token)
	if _, b := e.balances(token, a.Id); b.SpentToday != "0.00" {
		t.Errorf("a new agent spent %q today, want 0.00", b.SpentToday)
	}
	today := e.clk.Now().UTC().Truncate(24 * time.Hour)
	for day, micro := range map[time.Time]int64{today: 3_250_000, today.AddDate(0, 0, -1): 9_000_000} {
		if _, err := e.pool.Exec(context.Background(), "insert into limit_usage (agent_id, usage_date, used_micro) values ($1, $2, $3)", a.Id, day, micro); err != nil {
			t.Fatal(err)
		}
	}
	if _, b := e.balances(token, a.Id); b.SpentToday != "3.25" {
		t.Errorf("spent today = %q, want 3.25 (yesterday's 9.00 does not count)", b.SpentToday)
	}
}
