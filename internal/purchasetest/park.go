//go:build integration

// Package purchasetest puts a purchase into a state a test needs without running the pay flow.
package purchasetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/wallet"
)

// Waiting reserves a 1.50 USDC wallet purchase at seller.test for the agent and parks it as the pay flow does when the
// agent's owner asks to confirm: awaiting_confirmation for 15 minutes, its reservation kept, its event written. The
// agent's rules must ask for a confirmation.
func Waiting(t *testing.T, pool *pgxpool.Pool, clk clock.Clock, balances budget.BalanceReader, agent uuid.UUID) uuid.UUID {
	t.Helper()
	return park(t, pool, clk, balances, agent, func(uuid.UUID) []byte { return []byte("sealed-state-marker") })
}

// WaitingOwnerHeld is Waiting for an owner-held agent, with a real resume state sealed by sealer: the one the gateway's
// purchases service opens, so its payment read and signed confirm work on it. payTo is the payee the state names.
func WaitingOwnerHeld(t *testing.T, pool *pgxpool.Pool, clk clock.Clock, balances budget.BalanceReader, sealer wallet.Keystore, agent uuid.UUID, payTo string) uuid.UUID {
	t.Helper()
	return park(t, pool, clk, balances, agent, func(id uuid.UUID) []byte {
		// The field names and the associated data copy the purchases package's resume state: if they drift, opening it fails loudly.
		plain, err := json.Marshal(map[string]string{"url": "https://seller.test/nft/1", "method": "GET", "pay_to": payTo})
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := sealer.Seal(plain, []byte("purchase-resume:"+id.String()))
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	})
}

func park(t *testing.T, pool *pgxpool.Pool, clk clock.Clock, balances budget.BalanceReader, agent uuid.UUID, state func(uuid.UUID) []byte) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	out, err := budget.NewService(pool, clk, balances).Reserve(ctx, budget.Request{AgentID: agent, DedupeKey: uuid.NewString(), Rail: "x402", Source: "wallet",
		SellerHost: "seller.test", Currency: "USDC", AmountMicro: 1_500_000})
	if err != nil || out.Reservation == nil || !out.Confirm {
		t.Fatalf("Reserve: %+v, %v", out, err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	p, err := q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: out.Purchase.ID, ConfirmBy: clk.Now().Add(15 * time.Minute), ConfirmState: state(out.Purchase.ID), Now: clk.Now()})
	if err == nil {
		err = events.Record(ctx, q, clk.Now(), p)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}
