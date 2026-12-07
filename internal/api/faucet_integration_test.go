//go:build integration

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/wallet"
)

const faucetGrant = 2_000_000

// newFaucetEnv is an env whose gateway grants each new agent 2.00 from the faucet, at most perDay a UTC day.
func newFaucetEnv(t *testing.T, pool *pgxpool.Pool, perDay int32) *env {
	return newEnvWith(t, pool, true, nil, nil, func(d *api.Deps) {
		d.Faucet = &api.Faucet{GrantMicro: faucetGrant, PerDay: perDay}
	})
}

func TestFaucet_GrantOncePerAgent_Duplicate(t *testing.T) {
	e := newFaucetEnv(t, dbtest.New(t), 50)
	_, token := e.signUp("a@example.com")
	first, a := e.createAgent(token, "same", createBody)
	second, _ := e.createAgent(token, "same", createBody)
	if first.Code != http.StatusCreated || second.Body.String() != first.Body.String() {
		t.Fatalf("replies: %d, then %d %s", first.Code, second.Code, second.Body)
	}
	if n := e.count("select count(*) from agents"); n != 1 {
		t.Fatalf("%d agents, want 1", n)
	}
	var id uuid.UUID
	var amount int64
	var status string
	var nonce []byte
	err := e.pool.QueryRow(context.Background(), "select id, amount_micro, status, nonce from faucet_grants where agent_id = $1", a.Id).
		Scan(&id, &amount, &status, &nonce)
	if err != nil {
		t.Fatalf("the agent's grant: %v", err)
	}
	if want := wallet.Nonce(id); amount != faucetGrant || status != "pending" || string(nonce) != string(want[:]) {
		t.Errorf("grant %d %q, nonce from its ID %v; want 2.00 pending", amount, status, string(nonce) == string(want[:]))
	}
	if n := e.count("select count(*) from faucet_grants"); n != 1 {
		t.Errorf("%d grants, want 1", n)
	}
	if n := e.count("select granted from faucet_days"); n != 1 {
		t.Errorf("the day counts %d grants, want 1", n)
	}
}

func TestFaucet_ConcurrentCreates_DailyCapHolds(t *testing.T) {
	e := newFaucetEnv(t, dbtest.NewLimited(t, 2), 5)
	_, token := e.signUp("a@example.com")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/agents", token, uuid.NewString(), createBody)
	})
	for i, rec := range replies {
		if rec.Code != http.StatusCreated {
			t.Errorf("create %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents"); n != 20 {
		t.Errorf("%d agents, want 20: a day at its cap still creates agents", n)
	}
	if n := e.count("select count(*) from faucet_grants"); n != 5 {
		t.Errorf("%d grants, want the cap of 5", n)
	}
	if n := e.count("select granted from faucet_days"); n != 5 {
		t.Errorf("the day counts %d, want 5", n)
	}
}

func TestFaucet_ConcurrentSameKey_OneGrant(t *testing.T) {
	e := newFaucetEnv(t, dbtest.NewLimited(t, 2), 50)
	_, token := e.signUp("a@example.com")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/agents", token, "shared", createBody)
	})
	for i, rec := range replies {
		if rec.Code != http.StatusCreated || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents") + e.count("select count(*) from faucet_grants") + e.count("select granted from faucet_days"); n != 3 {
		t.Errorf("agents, grants and the day count add up to %d, want 1 each", n)
	}
}

func TestFaucet_OffWithoutKey_AgentStillCreated(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	if a.WalletAddress == "" {
		t.Fatal("no wallet")
	}
	if n := e.count("select count(*) from faucet_grants") + e.count("select count(*) from faucet_days"); n != 0 {
		t.Errorf("%d faucet rows with the faucet off, want none", n)
	}
}

func TestFaucet_CapResetsByUTCDay(t *testing.T) {
	e := newFaucetEnv(t, dbtest.New(t), 1)
	// t0 is 12:00 UTC: one second before midnight, then one second after.
	e.clk.Advance(12*time.Hour - time.Second)
	_, token := e.signUp("a@example.com")
	e.mustCreateAgent(token)
	e.mustCreateAgent(token)
	if n := e.count("select count(*) from faucet_grants"); n != 1 {
		t.Fatalf("%d grants on the first day, want the cap of 1", n)
	}
	e.clk.Advance(2 * time.Second)
	a := e.mustCreateAgent(token)
	if n := e.count("select count(*) from faucet_grants where agent_id = $1 and usage_date = '2026-12-06'", a.Id); n != 1 {
		t.Errorf("the first agent of the next UTC day got %d grants dated 2026-12-06, want 1", n)
	}
	if n := e.count("select count(*) from faucet_days"); n != 2 {
		t.Errorf("%d day rows, want 2", n)
	}
}
