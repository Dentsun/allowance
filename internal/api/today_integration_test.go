//go:build integration

package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
)

// pay reserves amount micros for the agent on a rail the way the pay flow does, and returns the purchase ID.
func (e *env) pay(agent uuid.UUID, source string, amount int64) uuid.UUID {
	e.t.Helper()
	rq := budget.Request{AgentID: agent, DedupeKey: uuid.NewString(), Rail: "x402", Source: source, SellerHost: "seller.test", Currency: "USDC", AmountMicro: amount}
	if source == "card" {
		rq.Rail, rq.Currency = "checkout", "USD"
	}
	out, err := budget.NewService(e.pool, e.clk, e.wallet).Reserve(context.Background(), rq)
	if err != nil || out.Reservation == nil {
		e.t.Fatalf("pay %s %d: %+v, %v", source, amount, out, err)
	}
	return out.Purchase.ID
}

// sameAsCounter is the ADR 0058 equation seen from outside: the two rails add up to spent_today.
func sameAsCounter(t *testing.T, step string, b api.Balances, card, wallet, declined int64) {
	t.Helper()
	if b.Today != (api.Today{CardMicro: card, WalletMicro: wallet, Declined: declined}) {
		t.Errorf("%s: today = %+v, want card %d, wallet %d, declined %d", step, b.Today, card, wallet, declined)
	}
	if want := money.Format(b.Today.CardMicro + b.Today.WalletMicro); b.SpentToday != want {
		t.Errorf("%s: spent_today = %q but the two rails add up to %q", step, b.SpentToday, want)
	}
}

// Both rails, a rule decline and a refund, read back through the API: the split follows the reservations and stays equal
// to the counter, on the single read and on the batched list row.
func TestToday_SplitEqualsDailyCounter(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("split@example.com")
	a := e.mustCreateAgent(token)
	_, b := e.balances(token, a.Id)
	sameAsCounter(t, "a new agent", b, 0, 0, 0)

	card := e.pay(a.Id, "card", 1_250_000)
	e.pay(a.Id, "wallet", 500_000)
	if _, err := budget.NewService(e.pool, e.clk, e.wallet).Commit(context.Background(), card); err != nil {
		t.Fatal(err)
	}
	_, b = e.balances(token, a.Id)
	sameAsCounter(t, "both rails", b, 1_250_000, 500_000, 0)

	if _, err := budget.RefundIn(context.Background(), db.New(e.pool), card); err != nil {
		t.Fatal(err)
	}
	_, b = e.balances(token, a.Id)
	sameAsCounter(t, "the card purchase refunded", b, 0, 500_000, 0)

	status, list := e.listAgents(token, "?include=balances")
	row := byID(list)[a.Id]
	if status != http.StatusOK || row.Balances == nil || row.Balances.Today != b.Today {
		t.Errorf("list row today = %+v, want the single read's %+v", row.Balances, b.Today)
	}
}

// Only the gateway's own refusals count, and only today's: an issuer decline (its reservation released) and
// yesterday's decline do not.
func TestToday_DeclinedCountsRuleDeclinesOnly(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("declined@example.com")
	a := e.mustCreateAgent(token)
	svc := budget.NewService(e.pool, e.clk, e.wallet)
	over := budget.Request{AgentID: a.Id, DedupeKey: "over", Rail: "checkout", Source: "card", SellerHost: "seller.test", Currency: "USD", AmountMicro: 2_000_000}
	if out, err := svc.Reserve(context.Background(), over); err != nil || out.Decline == nil {
		t.Fatalf("over the cap: %+v, %v", out, err)
	}
	over.DedupeKey = "yesterday"
	out, err := svc.Reserve(context.Background(), over)
	if err != nil || out.Decline == nil {
		t.Fatalf("over the cap: %+v, %v", out, err)
	}
	if _, err := e.pool.Exec(context.Background(), "update purchases set created_at = $2 where id = $1", out.Purchase.ID, e.clk.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	issuerDeclined := e.pay(a.Id, "card", unitMicros)
	if _, err := e.pool.Exec(context.Background(), "update purchases set status = 'declined', reason = 'limit_exceeded' where id = $1", issuerDeclined); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Release(context.Background(), issuerDeclined); err != nil {
		t.Fatal(err)
	}

	_, b := e.balances(token, a.Id)
	sameAsCounter(t, "one rule decline today", b, 0, 0, 1)
}

const unitMicros = 1_000_000

// P6: another owner reads neither the agent's split nor, in a list, its row.
func TestToday_OtherOwner404(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("mine@example.com")
	a := e.mustCreateAgent(token)
	e.pay(a.Id, "wallet", unitMicros)
	other := e.signUpToken("theirs@example.com")

	rec := e.call(http.MethodGet, "/v1/agents/"+a.Id.String()+"/balances", other, "", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("another owner's split: status %d, want 404", rec.Code)
	}
	theirs := e.mustCreateAgent(other)
	status, list := e.listAgents(other, "?include=balances")
	row, ok := byID(list)[theirs.Id]
	if status != http.StatusOK || len(list) != 1 || !ok || row.Balances == nil || row.Balances.Today != (api.Today{}) {
		t.Errorf("another owner's list: status %d, %+v, want only their agent with an empty today", status, list)
	}
	if _, mine := e.listAgents(token, "?include=balances"); len(mine) != 1 || byID(mine)[a.Id].Balances == nil || byID(mine)[a.Id].Balances.Today.WalletMicro != unitMicros {
		t.Errorf("owner's list lost its own spend: %+v", mine)
	}
}
