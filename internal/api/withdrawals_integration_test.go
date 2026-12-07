//go:build integration

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/wallet"
)

const usdc = 1_000_000 // one USDC in micros

func withdrawalsPath(agentID uuid.UUID) string {
	return "/v1/agents/" + agentID.String() + "/wallet/withdrawals"
}

func withdrawalBody(to, amount string) string {
	return fmt.Sprintf(`{"to_address":%q,"amount":%q}`, to, amount)
}

func newAddress(t *testing.T) string {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(k.PublicKey).Hex()
}

// fundedAgent creates an agent through the API and mints micros into its wallet.
func fundedAgent(e *env, anvil *chaintest.Chain, token string, micros int64) agentReply {
	e.t.Helper()
	a := e.mustCreateAgent(token)
	anvil.Mint(e.t, a.WalletAddress, micros)
	syncToHead(e.t, anvil, e.clk)
	return a
}

func (e *env) withdraw(ctx context.Context, token string, agentID uuid.UUID, key, body string) *httptest.ResponseRecorder {
	return e.callCtx(ctx, http.MethodPost, withdrawalsPath(agentID), token, key, body)
}

// settle moves the clock past the reconciler's wait and runs it once.
func settle(t *testing.T, e *env, rec *purchases.Reconciler) {
	t.Helper()
	e.clk.Advance(11 * time.Second)
	if err := rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e *env) listWithdrawals(token string, agentID uuid.UUID) []api.Withdrawal {
	e.t.Helper()
	rec := e.call(http.MethodGet, withdrawalsPath(agentID), token, "", "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("list withdrawals: %d %s", rec.Code, rec.Body)
	}
	var out []api.Withdrawal
	decode(e.t, rec, &out)
	return out
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	var body api.Error
	if rec.Code == status {
		decode(t, rec, &body)
	}
	if rec.Code != status || body.Reason != reason {
		t.Fatalf("%d %s, want %d %s", rec.Code, rec.Body, status, reason)
	}
}

func TestWithdraw_Duplicate(t *testing.T) {
	e, anvil, rec := newChainEnv(t, dbtest.New(t))
	_, token := e.signUp("w@example.com")
	a := fundedAgent(e, anvil, token, 5*usdc)
	to := newAddress(t)

	first := e.withdraw(context.Background(), token, a.Id, "w1", withdrawalBody(to, "1.25"))
	second := e.withdraw(context.Background(), token, a.Id, "w1", withdrawalBody(to, "1.25"))
	if first.Code != http.StatusAccepted || second.Code != http.StatusAccepted || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s; want the same 202 twice", first.Code, first.Body, second.Code, second.Body)
	}
	var w api.Withdrawal
	decode(t, first, &w)
	if w.Status != api.WithdrawalStatusPending || w.Amount != "1.25" || w.ToAddress != to || w.AgentId != a.Id {
		t.Fatalf("reply %+v", w)
	}
	if n := e.count("select count(*) from withdrawals where agent_id = $1", a.Id); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
	settle(t, e, rec)
	if got := anvil.BalanceOf(t, to); got != 1_250_000 {
		t.Fatalf("destination holds %d, want one transfer of 1.25", got)
	}
	if !anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(w.Id)) {
		t.Fatal("the withdrawal's nonce is unused")
	}
	if got := e.listWithdrawals(token, a.Id); len(got) != 1 || got[0].Status != api.WithdrawalStatusConfirmed {
		t.Fatalf("list %+v, want one confirmed", got)
	}
	wantError(t, e.withdraw(context.Background(), token, a.Id, "w1", withdrawalBody(to, "2.00")), http.StatusConflict, "idempotency_conflict")
}

// The idempotency row is swept after 24 hours; the withdrawal's own link still refuses the key for that agent.
func TestWithdraw_KeyReusedAfterTheSweep_Conflict(t *testing.T) {
	e, anvil, _ := newChainEnv(t, dbtest.New(t))
	ownerID, token := e.signUp("w@example.com")
	a := fundedAgent(e, anvil, token, 5*usdc)
	body := withdrawalBody(newAddress(t), "1.00")
	if r := e.withdraw(context.Background(), token, a.Id, "k-sweep", body); r.Code != http.StatusAccepted {
		t.Fatalf("first: %d %s", r.Code, r.Body)
	}
	if _, err := e.pool.Exec(context.Background(), "delete from idempotency where owner_id = $1 and key = $2", ownerID, "k-sweep"); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.withdraw(context.Background(), token, a.Id, "k-sweep", body), http.StatusConflict, "idempotency_conflict")
	if n := e.count("select count(*) from withdrawals where agent_id = $1", a.Id); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
}

func TestWithdraw_Concurrent(t *testing.T) {
	e, anvil, rec := newChainEnv(t, dbtest.NewLimited(t, 2))
	_, token := e.signUp("w@example.com")
	a := fundedAgent(e, anvil, token, 5*usdc)
	to := newAddress(t)

	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.withdraw(ctx, token, a.Id, "same-key", withdrawalBody(to, "1.00"))
	})
	var id uuid.UUID
	for i, r := range replies {
		var w api.Withdrawal
		if r.Code != http.StatusAccepted {
			t.Fatalf("reply %d: %d %s", i, r.Code, r.Body)
		}
		decode(t, r, &w)
		if i == 0 {
			id = w.Id
		}
		if w.Id != id {
			t.Fatalf("reply %d names withdrawal %s, want %s", i, w.Id, id)
		}
	}
	if n := e.count("select count(*) from withdrawals where agent_id = $1", a.Id); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
	settle(t, e, rec)
	if got := anvil.BalanceOf(t, to); got != usdc {
		t.Fatalf("destination holds %d, want one transfer of 1.00", got)
	}
}

func TestWithdraw_ConcurrentDifferentKeys_NeverOverdraw(t *testing.T) {
	e, anvil, rec := newChainEnv(t, dbtest.New(t))
	_, token := e.signUp("w@example.com")
	a := fundedAgent(e, anvil, token, 5*usdc)
	to := newAddress(t)

	replies := burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		return e.withdraw(ctx, token, a.Id, fmt.Sprintf("k%d", i), withdrawalBody(to, "1.00"))
	})
	accepted := 0
	for i, r := range replies {
		switch r.Code {
		case http.StatusAccepted:
			accepted++
		case http.StatusUnprocessableEntity:
			wantError(t, r, http.StatusUnprocessableEntity, "insufficient_wallet_funds")
		default:
			t.Fatalf("reply %d: %d %s", i, r.Code, r.Body)
		}
	}
	if accepted != 5 {
		t.Fatalf("%d accepted, want exactly 5 of 1.00 from 5.00", accepted)
	}
	settle(t, e, rec)
	if got := anvil.BalanceOf(t, to); got != 5*usdc {
		t.Fatalf("destination holds %d, want 5.00", got)
	}
	if got := anvil.BalanceOf(t, a.WalletAddress); got != 0 {
		t.Fatalf("wallet holds %d, want 0", got)
	}
}

func TestWithdraw_OtherOwner404(t *testing.T) {
	e, anvil, _ := newChainEnv(t, dbtest.New(t))
	_, ownerA := e.signUp("a@example.com")
	_, ownerB := e.signUp("b@example.com")
	a := fundedAgent(e, anvil, ownerA, 5*usdc)
	body := withdrawalBody(newAddress(t), "1.00")

	for name, id := range map[string]uuid.UUID{"another owner's agent": a.Id, "an unknown agent": uuid.New()} {
		wantError(t, e.withdraw(context.Background(), ownerB, id, "k-"+name, body), http.StatusNotFound, "not_found")
		wantError(t, e.call(http.MethodGet, withdrawalsPath(id), ownerB, "", ""), http.StatusNotFound, "not_found")
	}
	if n := e.count("select count(*) from withdrawals"); n != 0 {
		t.Fatalf("%d rows, want none", n)
	}
}

func TestWithdraw_BadInput400(t *testing.T) {
	e, anvil, _ := newChainEnv(t, dbtest.New(t))
	_, token := e.signUp("w@example.com")
	a := fundedAgent(e, anvil, token, 5*usdc)
	to := newAddress(t)

	bodies := map[string]string{
		"non-hex address":  withdrawalBody("0xZZ0000000000000000000000000000000000000000", "1.00"),
		"short address":    withdrawalBody("0x1234", "1.00"),
		"zero address":     withdrawalBody(common.Address{}.Hex(), "1.00"),
		"zero amount":      withdrawalBody(to, "0"),
		"negative amount":  withdrawalBody(to, "-1"),
		"seven decimals":   withdrawalBody(to, "1.0000001"),
		"not a number":     withdrawalBody(to, "abc"),
		"unknown field":    fmt.Sprintf(`{"to_address":%q,"amount":"1.00","memo":"x"}`, to),
		"missing amount":   fmt.Sprintf(`{"to_address":%q}`, to),
		"not a JSON value": `{`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			wantError(t, e.withdraw(context.Background(), token, a.Id, "k-"+name, body), http.StatusBadRequest, "invalid_request")
		})
	}
	if n := e.count("select count(*) from withdrawals"); n != 0 {
		t.Fatalf("%d rows, want none", n)
	}
}

func TestWithdraw_FrozenAndClosedAgents_MayWithdraw(t *testing.T) {
	e, anvil, rec := newChainEnv(t, dbtest.New(t))
	_, token := e.signUp("w@example.com")
	frozen := fundedAgent(e, anvil, token, 5*usdc)
	closed := fundedAgent(e, anvil, token, 5*usdc)
	if r := e.call(http.MethodPatch, "/v1/agents/"+frozen.Id.String(), token, uuid.NewString(), `{"frozen":true}`); r.Code != http.StatusOK {
		t.Fatalf("freeze: %d %s", r.Code, r.Body)
	}
	if r := e.call(http.MethodDelete, "/v1/agents/"+closed.Id.String(), token, uuid.NewString(), ""); r.Code != http.StatusOK {
		t.Fatalf("close: %d %s", r.Code, r.Body)
	}
	to := newAddress(t)
	for _, a := range []agentReply{frozen, closed} {
		if r := e.withdraw(context.Background(), token, a.Id, "k-"+a.Id.String(), withdrawalBody(to, "2.00")); r.Code != http.StatusAccepted {
			t.Fatalf("withdraw from agent %s: %d %s", a.Id, r.Code, r.Body)
		}
	}
	settle(t, e, rec)
	if got := anvil.BalanceOf(t, to); got != 4*usdc {
		t.Fatalf("destination holds %d, want 4.00", got)
	}
}

func TestWithdraw_NoRelayer_503(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("w@example.com")
	a := e.mustCreateAgent(token)
	wantError(t, e.withdraw(context.Background(), token, a.Id, "k1", withdrawalBody(newAddress(t), "1.00")), http.StatusServiceUnavailable, "withdrawals_off")
	if n := e.count("select count(*) from withdrawals"); n != 0 {
		t.Fatalf("%d rows, want none", n)
	}
}

func TestListWithdrawals_NewestFirstAndOwnerOnly(t *testing.T) {
	e, anvil, _ := newChainEnv(t, dbtest.New(t))
	_, ownerA := e.signUp("a@example.com")
	_, ownerB := e.signUp("b@example.com")
	a := fundedAgent(e, anvil, ownerA, 5*usdc)
	b := fundedAgent(e, anvil, ownerB, 5*usdc)
	to := newAddress(t)

	var ids []uuid.UUID
	for i, amount := range []string{"1.00", "2.00"} {
		r := e.withdraw(context.Background(), ownerA, a.Id, fmt.Sprintf("a%d", i), withdrawalBody(to, amount))
		if r.Code != http.StatusAccepted {
			t.Fatalf("withdraw %s: %d %s", amount, r.Code, r.Body)
		}
		var w api.Withdrawal
		decode(t, r, &w)
		ids = append(ids, w.Id)
	}
	if r := e.withdraw(context.Background(), ownerB, b.Id, "b0", withdrawalBody(to, "3.00")); r.Code != http.StatusAccepted {
		t.Fatalf("owner B's withdrawal: %d %s", r.Code, r.Body)
	}

	got := e.listWithdrawals(ownerA, a.Id)
	if len(got) != 2 || got[0].Id != ids[1] || got[1].Id != ids[0] || got[0].Amount != "2.00" {
		t.Fatalf("owner A's list %+v, want the 2.00 then the 1.00", got)
	}
	for _, w := range got {
		if w.AgentId != a.Id || w.Status != api.WithdrawalStatusSubmitted || w.TxHash == "" {
			t.Fatalf("withdrawal %+v, want owner A's agent's, submitted with a hash", w)
		}
	}
	if got := e.listWithdrawals(ownerB, b.Id); len(got) != 1 || got[0].AgentId != b.Id {
		t.Fatalf("owner B's list %+v, want only B's one", got)
	}
}
