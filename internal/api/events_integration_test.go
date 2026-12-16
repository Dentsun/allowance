//go:build integration

package api_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
)

// endPurchase writes a declined purchase and its event in one transaction, as the gateway does for a rule decline.
func (e *env) endPurchase(agent uuid.UUID, key string) db.Purchase {
	e.t.Helper()
	return e.endPurchaseAt(agent, key, time.Now().UTC())
}

// endPurchaseAt is endPurchase with the event stamped now by the gateway's clock.
func (e *env) endPurchaseAt(agent uuid.UUID, key string, now time.Time) db.Purchase {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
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

// readEvents calls GET /v1/events with query and decodes the page.
func (e *env) readEvents(token, query string) api.EventPage {
	e.t.Helper()
	rec := e.call(http.MethodGet, "/v1/events"+query, token, "", "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET /v1/events%s = %d %s", query, rec.Code, rec.Body)
	}
	var page api.EventPage
	decode(e.t, rec, &page)
	return page
}

func seqsOf(page api.EventPage) []int64 {
	out := []int64{}
	for _, ev := range page.Events {
		out = append(out, ev.Seq)
	}
	return out
}

// ADR 0097. newEnv has no webhook keystore, as a hosted gateway has none, and the owner sets no webhook: the read still works.
func TestEventsRead_PagesBySeq(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("reader@example.com")
	agent := e.insertAgent(owner)
	var written []db.Purchase
	for i := range 5 {
		written = append(written, e.endPurchaseAt(agent, "page-"+strconv.Itoa(i), t0.Add(-time.Hour)))
	}

	var got []api.Event
	after := int64(0)
	for range 3 {
		page := e.readEvents(token, "?limit=2&after="+strconv.FormatInt(after, 10))
		if len(page.Events) == 0 || len(page.Events) > 2 {
			t.Fatalf("page after %d = %v", after, seqsOf(page))
		}
		if last := page.Events[len(page.Events)-1].Seq; page.NextAfter != last {
			t.Fatalf("next_after = %d, want the last seq %d", page.NextAfter, last)
		}
		got = append(got, page.Events...)
		after = page.NextAfter
	}
	if page := e.readEvents(token, "?after="+strconv.FormatInt(after, 10)); len(page.Events) != 0 || page.NextAfter != after {
		t.Fatalf("past the end: %v, next_after %d; want none and %d", seqsOf(page), page.NextAfter, after)
	}
	if len(got) != 5 {
		t.Fatalf("read %d events, want 5", len(got))
	}
	for i, ev := range got {
		if i > 0 && ev.Seq <= got[i-1].Seq {
			t.Fatalf("seqs not ascending: %d after %d", ev.Seq, got[i-1].Seq)
		}
		purchase, _ := ev.Data.Purchase.(map[string]any)
		if ev.Type != "purchase.declined" || !ev.CreatedAt.Equal(t0.Add(-time.Hour)) || ev.Id == uuid.Nil ||
			purchase["id"] != written[i].ID.String() || purchase["amount"] != "1.50" || purchase["status"] != "declined" {
			t.Fatalf("event %d = %+v", i, ev)
		}
	}
	if page := e.readEvents(token, ""); len(page.Events) != 5 || page.NextAfter != got[4].Seq {
		t.Fatalf("with no parameters: %v, next_after %d", seqsOf(page), page.NextAfter)
	}
}

func TestEventsRead_AnotherOwnersEventsNeverAppear(t *testing.T) {
	e := newEnv(t)
	ownerA, tokenA := e.signUp("a@example.com")
	ownerB, tokenB := e.signUp("b@example.com")
	agentA, agentB := e.insertAgent(ownerA), e.insertAgent(ownerB)
	mine := map[string]uuid.UUID{}
	for i := range 3 {
		mine[e.endPurchaseAt(agentA, "a-"+strconv.Itoa(i), t0.Add(-time.Hour)).ID.String()] = ownerA
		mine[e.endPurchaseAt(agentB, "b-"+strconv.Itoa(i), t0.Add(-time.Hour)).ID.String()] = ownerB
	}
	for _, c := range []struct {
		token string
		owner uuid.UUID
	}{{tokenA, ownerA}, {tokenB, ownerB}} {
		page := e.readEvents(c.token, "")
		if len(page.Events) != 3 {
			t.Fatalf("%d events, want the owner's 3", len(page.Events))
		}
		for _, ev := range page.Events {
			purchase, _ := ev.Data.Purchase.(map[string]any)
			id, _ := purchase["id"].(string)
			if mine[id] != c.owner {
				t.Fatalf("an owner was shown another owner's event: %+v", ev)
			}
		}
	}
}

// ADR 0097: next_after stops before the first event younger than ten seconds, also when an older one follows it (clocks
// that disagree), so a number handed out just before a young event and not yet committed is not skipped.
func TestEventsRead_NextAfterHoldsBackYoungEvents(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("young@example.com")
	agent := e.insertAgent(owner)
	e.endPurchaseAt(agent, "y-1", t0.Add(-20*time.Second))
	e.endPurchaseAt(agent, "y-2", t0.Add(-10*time.Second)) // exactly ten seconds old: not young
	e.endPurchaseAt(agent, "y-3", t0.Add(-9*time.Second))
	e.endPurchaseAt(agent, "y-4", t0.Add(-30*time.Second))

	page := e.readEvents(token, "")
	seqs := seqsOf(page)
	if len(seqs) != 4 {
		t.Fatalf("young events are still returned: got %v", seqs)
	}
	if page.NextAfter != seqs[1] {
		t.Fatalf("next_after = %d, want %d (before the young event %d)", page.NextAfter, seqs[1], seqs[2])
	}
	if p := e.readEvents(token, "?after="+strconv.FormatInt(seqs[1], 10)); p.NextAfter != seqs[1] || len(p.Events) != 2 {
		t.Fatalf("a page that starts young: %v, next_after %d; want next_after to stay %d", seqsOf(p), p.NextAfter, seqs[1])
	}
	e.clk.Advance(time.Second)
	if p := e.readEvents(token, ""); p.NextAfter != seqs[3] {
		t.Fatalf("once nothing is young: next_after = %d, want %d", p.NextAfter, seqs[3])
	}
}

func TestEventsRead_LimitBounds(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("limits@example.com")
	agent := e.insertAgent(owner)
	for i := range 51 {
		e.endPurchaseAt(agent, "l-"+strconv.Itoa(i), t0.Add(-time.Hour))
	}
	for _, q := range []string{"?limit=0", "?limit=101", "?limit=-1", "?limit=x", "?after=-1", "?after=x"} {
		if rec := e.call(http.MethodGet, "/v1/events"+q, token, "", ""); rec.Code != http.StatusBadRequest || reasonOf(t, rec) != "invalid_request" {
			t.Errorf("GET /v1/events%s = %d %s, want 400 invalid_request", q, rec.Code, rec.Body)
		}
	}
	for q, want := range map[string]int{"": 50, "?limit=1": 1, "?limit=100": 51} {
		if page := e.readEvents(token, q); len(page.Events) != want {
			t.Errorf("GET /v1/events%s: %d events, want %d", q, len(page.Events), want)
		}
	}
	if rec := e.call(http.MethodGet, "/v1/events", "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d, want 401", rec.Code)
	}
}
