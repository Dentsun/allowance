//go:build integration

package api_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
)

// endPurchase writes a declined purchase and its event in one transaction, as the gateway does for a rule decline.
func (e *env) endPurchase(agent uuid.UUID, key string) db.Purchase {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	now := time.Now().UTC()
	p, err := q.InsertPurchase(ctx, db.InsertPurchaseParams{AgentID: agent, SellerHost: "shop.example", Rail: "x402", Source: "wallet", DedupeKey: key,
		AmountMicro: 1_500_000, Currency: "USDC", Status: "declined", Reason: "limit_exceeded", Raw: []byte(`{"decline":{"reason":"limit_exceeded","rule":"per_purchase_cap","values":{"amount_micro":1500000,"cap_micro":1000000}}}`),
		CreatedAt: now})
	if err == nil {
		err = events.Record(ctx, q, now, p)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

// B26: the same events appear on the activity stream.
func TestActivityStream_B26_ShowsPurchaseEvents(t *testing.T) {
	e := newEnv(t)
	agent, stream, _ := openOwnStream(t, e)

	p := e.endPurchase(agent, "ev-1")

	ev := next(t, stream)
	in, _ := ev.data.Input.(map[string]any)
	out, _ := ev.data.Output.(map[string]any)
	if ev.data.Kind != "purchase" || ev.data.Tool != "" || in["event"] != "purchase.declined" || in["purchase_id"] != p.ID.String() || out["status"] != "declined" || out["amount"] != "1.50" {
		t.Fatalf("stream event = %+v, input %v, output %v", ev.data, in, out)
	}
	expectQuiet(t, stream)
}
