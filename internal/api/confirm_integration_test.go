//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/events"
)

// B25: the owner's confirm and reject, and the rules that make a purchase wait.

// payments counts the payments the confirm route starts. Refusing makes it answer as a gateway that is shutting down does.
type payments struct {
	refuse atomic.Bool
	n      atomic.Int64
}

func (p *payments) start(id uuid.UUID) bool {
	if p.refuse.Load() {
		return false
	}
	p.n.Add(1)
	return true
}

func newConfirmEnv(t *testing.T, limited bool, opts ...func(*api.Deps)) (*env, *payments) {
	t.Helper()
	p := &payments{}
	pool := dbtest.New(t)
	if limited {
		pool = dbtest.NewLimited(t, 2)
	}
	e := newEnvWith(t, pool, true, nil, nil, append([]func(*api.Deps){func(d *api.Deps) { d.ResumePayment = p.start }}, opts...)...)
	return e, p
}

const confirmAgentBody = `{"name":"Scout","rules":{"per_purchase":"1.5","daily":"10","allowed_sellers":["seller.test"],"confirm":"always"}}`

// waiting reserves a purchase for the agent and parks it, as the pay flow does when the agent's owner asks to confirm.
func (e *env) waiting(agent uuid.UUID) uuid.UUID {
	e.t.Helper()
	ctx := context.Background()
	out, err := budget.NewService(e.pool, e.clk, e.wallet).Reserve(ctx, budget.Request{AgentID: agent, DedupeKey: uuid.NewString(), Rail: "x402", Source: "wallet",
		SellerHost: "seller.test", Currency: "USDC", AmountMicro: 1_500_000})
	if err != nil || out.Reservation == nil || !out.Confirm {
		e.t.Fatalf("Reserve: %+v, %v", out, err)
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	p, err := q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: out.Purchase.ID, ConfirmBy: e.clk.Now().Add(15 * time.Minute), ConfirmState: []byte("sealed-state-marker"), Now: e.clk.Now()})
	if err == nil {
		err = events.Record(ctx, q, e.clk.Now(), p)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return p.ID
}

func (e *env) eventTypes(purchase uuid.UUID) []string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), "select type from events where purchase_id = $1 order by id", purchase)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var types []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			e.t.Fatal(err)
		}
		types = append(types, s)
	}
	return types
}

func (e *env) reservationStatus(purchase uuid.UUID) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), "select status from reservations where purchase_id = $1", purchase).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) purchaseStatus(purchase uuid.UUID) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), "select status from purchases where id = $1", purchase).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func purchasePath(id uuid.UUID, verb string) string {
	return "/v1/purchases/" + id.String() + "/" + verb
}

func TestConfirm_Duplicate(t *testing.T) {
	e, started := newConfirmEnv(t, false)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	id := e.waiting(agent)

	first := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", "")
	second := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", "")
	if first.Code != http.StatusAccepted || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var p api.Purchase
	decode(t, first, &p)
	if p.Id != id || p.Status != "reserved" || p.ConfirmBy == nil {
		t.Fatalf("purchase = %+v", p)
	}
	if started.n.Load() != 1 {
		t.Fatalf("%d payments started, want 1", started.n.Load())
	}
	if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c2", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "purchase_not_waiting" {
		t.Fatalf("a new key on a purchase that was confirmed: %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(http.MethodPost, purchasePath(id, "reject"), token, "c3", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "purchase_not_waiting" {
		t.Fatalf("a reject of a purchase that was confirmed: %d %s", rec.Code, rec.Body)
	}
	if started.n.Load() != 1 {
		t.Fatalf("%d payments started, want 1", started.n.Load())
	}
	if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", `{"other":1}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "idempotency_conflict" {
		t.Fatalf("the key reused for another request: %d %s", rec.Code, rec.Body)
	}
}

func TestConfirm_Concurrent(t *testing.T) {
	e, started := newConfirmEnv(t, true)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)

	t.Run("twenty keys", func(t *testing.T) {
		id := e.waiting(agent)
		ok, notWaiting := 0, 0
		for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
			return e.callCtx(ctx, http.MethodPost, purchasePath(id, "confirm"), token, uuid.NewString(), "")
		}) {
			switch {
			case rec.Code == http.StatusAccepted:
				ok++
			case rec.Code == http.StatusConflict && reasonOf(t, rec) == "purchase_not_waiting":
				notWaiting++
			default:
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		}
		if ok != 1 || notWaiting != 19 || started.n.Load() != 1 {
			t.Fatalf("%d confirmed, %d refused, %d payments started, want 1, 19 and 1", ok, notWaiting, started.n.Load())
		}
	})
	t.Run("one key", func(t *testing.T) {
		id := e.waiting(agent)
		before := started.n.Load()
		var bodies []string
		for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
			return e.callCtx(ctx, http.MethodPost, purchasePath(id, "confirm"), token, "same-key", "")
		}) {
			if rec.Code != http.StatusAccepted {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
			bodies = append(bodies, rec.Body.String())
		}
		for _, b := range bodies {
			if b != bodies[0] {
				t.Fatalf("replies differ: %s and %s", b, bodies[0])
			}
		}
		if n := started.n.Load() - before; n != 1 {
			t.Fatalf("%d payments started, want 1", n)
		}
	})
}

func TestReject_Duplicate(t *testing.T) {
	e, started := newConfirmEnv(t, false)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	id := e.waiting(agent)

	first := e.call(http.MethodPost, purchasePath(id, "reject"), token, "r1", "")
	second := e.call(http.MethodPost, purchasePath(id, "reject"), token, "r1", "")
	if first.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var p api.Purchase
	decode(t, first, &p)
	if p.Id != id || p.Status != "declined" || p.Reason != "confirmation_rejected" || p.Rule != "confirmation" {
		t.Fatalf("purchase = %+v", p)
	}
	if e.reservationStatus(id) != "released" || !reflect.DeepEqual(e.eventTypes(id), []string{"purchase.awaiting_confirmation", "purchase.declined"}) {
		t.Fatalf("reservation %s, events %v", e.reservationStatus(id), e.eventTypes(id))
	}
	if rec := e.call(http.MethodPost, purchasePath(id, "reject"), token, "r2", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "purchase_not_waiting" {
		t.Fatalf("a new key on a purchase that was rejected: %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "r3", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "purchase_not_waiting" {
		t.Fatalf("a confirm of a purchase that was rejected: %d %s", rec.Code, rec.Body)
	}
	if started.n.Load() != 0 {
		t.Fatalf("%d payments started for a rejected purchase", started.n.Load())
	}
}

func TestReject_Concurrent(t *testing.T) {
	e, _ := newConfirmEnv(t, true)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	id := e.waiting(agent)
	ok, notWaiting := 0, 0
	for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, purchasePath(id, "reject"), token, uuid.NewString(), "")
	}) {
		switch {
		case rec.Code == http.StatusOK:
			ok++
		case rec.Code == http.StatusConflict && reasonOf(t, rec) == "purchase_not_waiting":
			notWaiting++
		default:
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	if ok != 1 || notWaiting != 19 || len(e.eventTypes(id)) != 2 || e.reservationStatus(id) != "released" {
		t.Fatalf("%d rejected, %d refused, events %v, reservation %s", ok, notWaiting, e.eventTypes(id), e.reservationStatus(id))
	}
}

// A confirm and a reject for one purchase at once: one wins, and a confirm that wins starts one payment.
func TestConfirmRejectConcurrent_B25_OneWinner(t *testing.T) {
	e, started := newConfirmEnv(t, true)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	for range 4 {
		id := e.waiting(agent)
		before := started.n.Load()
		confirmed, rejected := 0, 0
		for _, rec := range burst(t, 12, func(i int, ctx context.Context) *httptest.ResponseRecorder {
			verb := "confirm"
			if i%2 == 1 {
				verb = "reject"
			}
			return e.callCtx(ctx, http.MethodPost, purchasePath(id, verb), token, uuid.NewString(), "")
		}) {
			switch rec.Code {
			case http.StatusAccepted:
				confirmed++
			case http.StatusOK:
				rejected++
			case http.StatusConflict:
			default:
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		}
		paid := started.n.Load() - before
		if confirmed+rejected != 1 || paid != int64(confirmed) {
			t.Fatalf("%d confirmed, %d rejected, %d payments started", confirmed, rejected, paid)
		}
		if confirmed == 1 {
			// The payment is a stub here: put the purchase away so its reservation does not stay open.
			if _, err := e.pool.Exec(context.Background(), "update purchases set status = 'expired' where id = $1", id); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestConfirm_B25_Refusals(t *testing.T) {
	e, started := newConfirmEnv(t, false)
	ownerID, token := e.signUp("a@example.com")
	_, other := e.signUp("b@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	id := e.waiting(agent)

	if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), other, "x1", ""); rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
		t.Fatalf("another owner's confirm: %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(http.MethodPost, purchasePath(id, "reject"), other, "x2", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("another owner's reject: %d %s", rec.Code, rec.Body)
	}
	for _, status := range []string{"frozen", "closed"} {
		if _, err := e.pool.Exec(context.Background(), "update agents set status = $2 where id = $1", agent, status); err != nil {
			t.Fatal(err)
		}
		if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "x-"+status, ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "agent_not_active" {
			t.Fatalf("a confirm for a %s agent: %d %s", status, rec.Code, rec.Body)
		}
	}
	if _, err := e.pool.Exec(context.Background(), "update agents set status = 'active' where id = $1", agent); err != nil {
		t.Fatal(err)
	}
	if e.purchaseStatus(id) != "awaiting_confirmation" || started.n.Load() != 0 {
		t.Fatalf("status %s, %d payments started", e.purchaseStatus(id), started.n.Load())
	}

	// Past the wait, a confirm and a reject are refused until the reconciler expires the purchase.
	if _, err := e.pool.Exec(context.Background(), "update purchases set confirm_by = $2 where id = $1", id, e.clk.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"confirm", "reject"} {
		if rec := e.call(http.MethodPost, purchasePath(id, verb), token, "late-"+verb, ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "purchase_not_waiting" {
			t.Fatalf("a %s past the wait: %d %s", verb, rec.Code, rec.Body)
		}
	}
	// An agent past its own expiry cannot be confirmed for either.
	fresh := e.waiting(agent)
	if _, err := e.pool.Exec(context.Background(), "update agents set expires_at = $2 where id = $1", agent, e.clk.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if rec := e.call(http.MethodPost, purchasePath(fresh, "confirm"), token, "expired-agent", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "agent_not_active" {
		t.Fatalf("a confirm for an expired agent: %d %s", rec.Code, rec.Body)
	}
	_ = ownerID
}

// Once shutdown has begun the gateway starts no new payment. The confirm still commits and answers 202, and the
// purchase expires two minutes later if nobody asks again: ADR 0090's accepted limit.
func TestConfirm_B25_ShutdownStartsNoPayment(t *testing.T) {
	e, started := newConfirmEnv(t, false)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	id := e.waiting(agent)
	started.refuse.Store(true)
	if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "s1", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if started.n.Load() != 0 || e.purchaseStatus(id) != "reserved" {
		t.Fatalf("%d payments started, status %s", started.n.Load(), e.purchaseStatus(id))
	}
}

func TestPurchase_B25_AWaitingPurchaseShowsItsDeadlineAndNotItsState(t *testing.T) {
	e, _ := newConfirmEnv(t, false)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	id := e.waiting(agent)
	rec := e.call(http.MethodGet, "/v1/purchases/"+id.String(), token, "", "")
	var p api.Purchase
	decode(t, rec, &p)
	if rec.Code != http.StatusOK || p.Status != "awaiting_confirmation" || p.ConfirmBy == nil || !p.ConfirmBy.Equal(e.clk.Now().Add(15*time.Minute)) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "sealed-state-marker") || strings.Contains(rec.Body.String(), "confirm_state") {
		t.Fatalf("the resume state is in the reply: %s", rec.Body)
	}
	list := e.call(http.MethodGet, "/v1/agents/"+agent.String()+"/purchases", token, "", "")
	if strings.Contains(list.Body.String(), "sealed-state-marker") || !strings.Contains(list.Body.String(), `"awaiting_confirmation"`) {
		t.Fatalf("the list: %s", list.Body)
	}
}

// Closing an agent rejects its waiting purchases in the same transaction.
func TestCloseAgent_B25_RejectsWaitingPurchases(t *testing.T) {
	e, _ := newConfirmEnv(t, false)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, confirmAgentBody)
	one, two := e.waiting(agent), e.waiting(agent)
	otherAgent := e.createAgentFrom(token, confirmAgentBody)
	kept := e.waiting(otherAgent)

	if rec := e.call(http.MethodDelete, "/v1/agents/"+agent.String(), token, "close-1", ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for _, id := range []uuid.UUID{one, two} {
		if e.purchaseStatus(id) != "declined" || e.reservationStatus(id) != "released" ||
			!reflect.DeepEqual(e.eventTypes(id), []string{"purchase.awaiting_confirmation", "purchase.declined"}) {
			t.Fatalf("purchase %s: %s, reservation %s, events %v", id, e.purchaseStatus(id), e.reservationStatus(id), e.eventTypes(id))
		}
	}
	if e.purchaseStatus(kept) != "awaiting_confirmation" {
		t.Fatalf("another agent's purchase is %s", e.purchaseStatus(kept))
	}
	var reason string
	if err := e.pool.QueryRow(context.Background(), "select reason from purchases where id = $1", one).Scan(&reason); err != nil || reason != "confirmation_rejected" {
		t.Fatalf("reason %q (%v)", reason, err)
	}
	// Closing again changes nothing: no new events.
	e.call(http.MethodDelete, "/v1/agents/"+agent.String(), token, "close-2", "")
	if n := len(e.eventTypes(one)); n != 2 {
		t.Fatalf("%d events after a second close", n)
	}
}

func (e *env) createAgentFrom(token, body string) uuid.UUID {
	e.t.Helper()
	rec, a := e.createAgent(token, uuid.NewString(), body)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create agent: %d %s", rec.Code, rec.Body)
	}
	return a.Id
}

func (e *env) rulesOf(token string, agent uuid.UUID) api.Rules {
	e.t.Helper()
	rec := e.call(http.MethodGet, "/v1/agents/"+agent.String(), token, "", "")
	var a api.Agent
	decode(e.t, rec, &a)
	return a.Rules
}

func TestRules_B25_ConfirmEditKeepsTheVersion(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	agent := e.createAgentFrom(token, createBody)
	before := e.rulesOf(token, agent)
	if before.Confirm != api.Never || before.ConfirmAbove != nil {
		t.Fatalf("a new agent on test money: confirm %q above %v", before.Confirm, before.ConfirmAbove)
	}
	path := "/v1/agents/" + agent.String()

	for _, tc := range []struct {
		body       string
		confirm    api.ConfirmMode
		above      string
		wantEtagOK bool
	}{
		{`{"rules":{"confirm":"always"}}`, api.Always, "", true},
		{`{"rules":{"confirm":"above","confirm_above":"2.5"}}`, api.Above, "2.50", true},
		{`{"rules":{"confirm":"never"}}`, api.Never, "", true},
		{`{"rules":{"confirm":"above","confirm_above":"0.01"}}`, api.Above, "0.01", true},
	} {
		rec := e.call(http.MethodPatch, path, token, uuid.NewString(), tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.body, rec.Code, rec.Body)
		}
		var a api.Agent
		decode(t, rec, &a)
		got := e.rulesOf(token, agent)
		if a.Rules.Version != before.Version || got.Version != before.Version || got.Confirm != tc.confirm || a.Rules.Confirm != tc.confirm ||
			(tc.above == "") != (got.ConfirmAbove == nil) || (tc.above != "" && *got.ConfirmAbove != tc.above) {
			t.Fatalf("%s: reply %+v, read %+v, want confirm %s above %q at version %d", tc.body, a.Rules, got, tc.confirm, tc.above, before.Version)
		}
	}

	// A change to another rule raises the version, with or without the confirm setting.
	rec := e.call(http.MethodPatch, path, token, uuid.NewString(), `{"rules":{"daily":"11","confirm":"always"}}`)
	var a api.Agent
	decode(t, rec, &a)
	if rec.Code != http.StatusOK || a.Rules.Version != before.Version+1 || a.Rules.Confirm != api.Always {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// The same confirm setting again is a no-op.
	rec = e.call(http.MethodPatch, path, token, uuid.NewString(), `{"rules":{"confirm":"always"}}`)
	decode(t, rec, &a)
	if rec.Code != http.StatusOK || a.Rules.Version != before.Version+1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}

	for _, body := range []string{
		`{"rules":{"confirm":"above"}}`,
		`{"rules":{"confirm":"above","confirm_above":"0"}}`,
		`{"rules":{"confirm":"above","confirm_above":"-1"}}`,
		`{"rules":{"confirm":"above","confirm_above":"abc"}}`,
		`{"rules":{"confirm":"always","confirm_above":"1"}}`,
		`{"rules":{"confirm":"never","confirm_above":"1"}}`,
		`{"rules":{"confirm_above":"1"}}`,
		`{"rules":{"confirm":"sometimes"}}`,
	} {
		if rec := e.call(http.MethodPatch, path, token, uuid.NewString(), body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if got := e.rulesOf(token, agent); got.Confirm != api.Always || got.Version != before.Version+1 {
		t.Fatalf("a refused change altered the rules: %+v", got)
	}
}

func TestCreateAgent_B25_DefaultsToAlwaysUnderRealMoney(t *testing.T) {
	t.Run("real money on", func(t *testing.T) {
		e, _ := newConfirmEnv(t, false, func(d *api.Deps) { d.RealMoney = true })
		_, token := e.signUp("a@example.com")
		if got := e.rulesOf(token, e.createAgentFrom(token, createBody)); got.Confirm != api.Always || got.ConfirmAbove != nil {
			t.Fatalf("default = %s %v", got.Confirm, got.ConfirmAbove)
		}
		never := `{"name":"n","rules":{"per_purchase":"1","daily":"2","confirm":"never"}}`
		if got := e.rulesOf(token, e.createAgentFrom(token, never)); got.Confirm != api.Never {
			t.Fatalf("an explicit never: %s", got.Confirm)
		}
	})
	t.Run("test money", func(t *testing.T) {
		e, _ := newConfirmEnv(t, false)
		_, token := e.signUp("a@example.com")
		if got := e.rulesOf(token, e.createAgentFrom(token, createBody)); got.Confirm != api.Never {
			t.Fatalf("default = %s", got.Confirm)
		}
		above := `{"name":"n","rules":{"per_purchase":"1","daily":"2","confirm":"above","confirm_above":"0.5"}}`
		got := e.rulesOf(token, e.createAgentFrom(token, above))
		if got.Confirm != api.Above || got.ConfirmAbove == nil || *got.ConfirmAbove != "0.50" {
			t.Fatalf("above: %s %v", got.Confirm, got.ConfirmAbove)
		}
		always := e.rulesOf(token, e.createAgentFrom(token, confirmAgentBody))
		if always.Confirm != api.Always || always.ConfirmAbove != nil {
			t.Fatalf("always: %+v", always)
		}
	})
	t.Run("a refused create makes no agent", func(t *testing.T) {
		e, _ := newConfirmEnv(t, false)
		_, token := e.signUp("a@example.com")
		for _, rules := range []string{`"confirm":"above"`, `"confirm":"always","confirm_above":"1"`, `"confirm_above":"1"`, `"confirm":"above","confirm_above":"0"`} {
			body := `{"name":"n","rules":{"per_purchase":"1","daily":"2",` + rules + `}}`
			if rec, _ := e.createAgent(token, uuid.NewString(), body); rec.Code != http.StatusBadRequest {
				t.Errorf("%s: %d %s", rules, rec.Code, rec.Body)
			}
		}
		if n := e.count("select count(*) from agents"); n != 0 {
			t.Fatalf("%d agents exist", n)
		}
	})
}

func TestRules_B25_ListShowsTheConfirmSetting(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	e.createAgentFrom(token, confirmAgentBody)
	rec := e.call(http.MethodGet, "/v1/agents", token, "", "")
	var list []api.Agent
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].Rules.Confirm != api.Always {
		t.Fatalf("%d %s (%v)", rec.Code, rec.Body, err)
	}
}
