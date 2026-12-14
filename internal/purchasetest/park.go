//go:build integration

// Package purchasetest puts a purchase into a state a test needs without running the pay flow.
package purchasetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
)

// Waiting reserves a 1.50 USDC wallet purchase at seller.test for the agent and parks it as the pay flow does when the
// agent's owner asks to confirm: awaiting_confirmation for 15 minutes, its reservation kept, its event written. The
// agent's rules must ask for a confirmation.
func Waiting(t *testing.T, pool *pgxpool.Pool, clk clock.Clock, balances budget.BalanceReader, agent uuid.UUID) uuid.UUID {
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
	p, err := q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: out.Purchase.ID, ConfirmBy: clk.Now().Add(15 * time.Minute), ConfirmState: []byte("sealed-state-marker"), Now: clk.Now()})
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
