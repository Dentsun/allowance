//go:build integration

package events_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/wallet"
)

var t0 = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

type fx struct {
	t     *testing.T
	pool  *pgxpool.Pool
	clk   *clock.Fake
	keys  wallet.Keystore
	owner uuid.UUID
	agent uuid.UUID
}

func newFx(t *testing.T) *fx {
	t.Helper()
	keys, err := wallet.NewKeystore([]byte("0123456789abcdef0123456789abcdef"), "webhook secrets")
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{t: t, pool: dbtest.New(t), clk: clock.NewFake(t0), keys: keys}
	f.owner, f.agent = f.insertOwnerAndAgent("owner@example.com")
	return f
}

func (f *fx) insertOwnerAndAgent(email string) (owner, agent uuid.UUID) {
	f.t.Helper()
	ctx := context.Background()
	u := uuid.NewString()
	err := f.pool.QueryRow(ctx, `insert into owners (email, password_hash) values ($1, 'x') returning id`, email).Scan(&owner)
	if err == nil {
		err = f.pool.QueryRow(ctx, `insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref)
			values ($1, 'test agent', $2, 'alw_test', $3, $4) returning id`, owner, []byte(u), "0x"+u, u).Scan(&agent)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return owner, agent
}

// setWebhook gives the owner a webhook at url and returns its secret.
func (f *fx) setWebhook(url string) string { return f.setWebhookFor(f.owner, url) }

func (f *fx) setWebhookFor(owner uuid.UUID, url string) string {
	f.t.Helper()
	secret, err := events.NewSecret()
	if err != nil {
		f.t.Fatal(err)
	}
	sealed, err := f.keys.Seal([]byte(secret), events.SecretAAD(owner))
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = f.pool.Exec(context.Background(), `insert into owner_webhooks (owner_id, url, secret, created_at) values ($1, $2, $3, $4)
		on conflict (owner_id) do update set url = excluded.url, secret = excluded.secret`, owner, url, sealed, f.clk.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return secret
}

func (f *fx) purchase() db.Purchase { return f.purchaseFor(f.agent) }

func (f *fx) purchaseFor(agent uuid.UUID) db.Purchase {
	f.t.Helper()
	p, err := db.New(f.pool).InsertPurchase(context.Background(), db.InsertPurchaseParams{AgentID: agent, SellerHost: "shop.example", Rail: "x402",
		Source: "wallet", DedupeKey: uuid.NewString(), AmountMicro: 1_500_000, Currency: "USDC", Status: "approved", Raw: []byte(`{}`), CreatedAt: f.clk.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// event writes the event of a purchase reaching status, stamped at, and returns its ID.
func (f *fx) event(p db.Purchase, status string, at time.Time) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p.Status = status
	if err := events.Record(ctx, db.New(tx), at, p); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(ctx, `select id from events where purchase_id = $1 and type = $2`, p.ID, "purchase."+status).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

type row struct {
	attempts    int
	next        *time.Time
	deliveredAt *time.Time
	gaveUpAt    *time.Time
}

func (f *fx) row(id uuid.UUID) row {
	f.t.Helper()
	var r row
	err := f.pool.QueryRow(context.Background(), `select attempts, next_attempt_at, delivered_at, gave_up_at from events where id = $1`, id).
		Scan(&r.attempts, &r.next, &r.deliveredAt, &r.gaveUpAt)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fx) deliverer() *events.Deliverer {
	return events.NewDeliverer(f.pool, f.clk, f.keys, events.NewClient(true), true)
}

func (f *fx) once(d *events.Deliverer) int {
	f.t.Helper()
	n, err := d.Once(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

type delivery struct {
	header http.Header
	body   []byte
}

func (d delivery) eventID() string { return d.header.Get("Allowance-Event-Id") }

// receiver is a webhook receiver. reply picks the status for the n-th request (from 1).
type receiver struct {
	*httptest.Server
	mu    sync.Mutex
	got   []delivery
	reply func(n int, d delivery) int
}

func newReceiver(t *testing.T, reply func(n int, d delivery) int) *receiver {
	t.Helper()
	r := &receiver{reply: reply}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		d := delivery{header: req.Header.Clone(), body: body}
		r.mu.Lock()
		r.got = append(r.got, d)
		n := len(r.got)
		r.mu.Unlock()
		status := http.StatusOK
		if r.reply != nil {
			status = r.reply(n, d)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) deliveries() []delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]delivery(nil), r.got...)
}

func always(status int) func(int, delivery) int { return func(int, delivery) int { return status } }

var signatureShape = regexp.MustCompile(`^t=(\d+),v1=([0-9a-f]{64})$`)

func TestDeliver_B26_SignedAndVerifiable(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, nil)
	secret := f.setWebhook(r.URL)
	p := f.purchase()
	id := f.event(p, "approved", f.clk.Now())

	f.clk.Advance(3 * time.Second)
	if n := f.once(f.deliverer()); n != 1 {
		t.Fatalf("sent %d, want 1", n)
	}
	got := r.deliveries()
	if len(got) != 1 {
		t.Fatalf("%d deliveries", len(got))
	}
	d := got[0]
	if d.eventID() != id.String() || d.header.Get("Allowance-Event-Type") != "purchase.approved" || d.header.Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", d.header)
	}
	m := signatureShape.FindStringSubmatch(d.header.Get("Allowance-Signature"))
	if m == nil {
		t.Fatalf("signature %q", d.header.Get("Allowance-Signature"))
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(m[1] + "." + string(d.body)))
	if !hmac.Equal([]byte(m[2]), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		t.Fatal("the signature does not verify over the exact bytes received")
	}
	if m[1] != strconv.FormatInt(f.clk.Now().Unix(), 10) {
		t.Errorf("signed at %s, want the send time %d", m[1], f.clk.Now().Unix())
	}
	var body struct {
		ID        uuid.UUID `json:"id"`
		Type      string    `json:"type"`
		CreatedAt time.Time `json:"created_at"`
		Data      struct {
			Purchase map[string]any `json:"purchase"`
		} `json:"data"`
	}
	if err := json.Unmarshal(d.body, &body); err != nil {
		t.Fatal(err)
	}
	if body.ID != id || body.Type != "purchase.approved" || !body.CreatedAt.Equal(t0) || body.Data.Purchase["id"] != p.ID.String() || body.Data.Purchase["amount"] != "1.50" {
		t.Fatalf("body = %s", d.body)
	}
	if s := f.row(id); s.attempts != 1 || s.deliveredAt == nil || s.gaveUpAt != nil {
		t.Fatalf("row = %+v", s)
	}
	if n := f.once(f.deliverer()); n != 0 || len(r.deliveries()) != 1 {
		t.Fatalf("a delivered event was sent again: %d", n)
	}
}

// ADR 0091: gaps of 1m, 5m, 25m, 2h, then 6h from the previous attempt; no attempt after 24h; then given up.
func TestDeliver_B26_RetryScheduleAndGiveUpAfterLastAttemptWithin24h(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, always(http.StatusInternalServerError))
	f.setWebhook(r.URL)
	id := f.event(f.purchase(), "approved", t0)
	d := f.deliverer()

	at := []time.Duration{0, time.Minute, 6 * time.Minute, 31 * time.Minute, 2*time.Hour + 31*time.Minute,
		8*time.Hour + 31*time.Minute, 14*time.Hour + 31*time.Minute, 20*time.Hour + 31*time.Minute}
	prev := time.Duration(0)
	for i, off := range at {
		if i > 0 {
			f.clk.Advance(off - prev - time.Second)
			if n := f.once(d); n != 0 {
				t.Fatalf("attempt %d was made a second before its time", i+1)
			}
			f.clk.Advance(time.Second)
		}
		if n := f.once(d); n != 1 {
			t.Fatalf("attempt %d at +%v: sent %d, want 1", i+1, off, n)
		}
		if s := f.row(id); s.attempts != i+1 {
			t.Fatalf("after attempt %d: %+v", i+1, s)
		}
		prev = off
	}
	s := f.row(id)
	if s.gaveUpAt == nil || s.next != nil || s.deliveredAt != nil {
		t.Fatalf("after the last attempt that fits in 24 hours: %+v, want given up", s)
	}
	f.clk.Advance(48 * time.Hour)
	if n := f.once(d); n != 0 || len(r.deliveries()) != len(at) {
		t.Fatalf("a given-up event was sent again (%d now, %d in all)", n, len(r.deliveries()))
	}
}

// ADR 0091: a claim whose send recorded nothing counts as a failed attempt, and the gap that follows it is the same.
func TestDeliver_B26_LapsedClaimCountsAsAnAttempt(t *testing.T) {
	f := newFx(t)
	ctx, crash := context.WithCancel(context.Background())
	defer crash()
	r := newReceiver(t, func(n int, _ delivery) int {
		if n == 3 {
			crash() // the gateway goes away mid-send
			time.Sleep(50 * time.Millisecond)
		}
		if n < 3 {
			return http.StatusBadGateway
		}
		return http.StatusOK
	})
	f.setWebhook(r.URL)
	id := f.event(f.purchase(), "approved", t0)
	d := f.deliverer()

	f.once(d) // +0
	f.clk.Advance(time.Minute)
	f.once(d) // +1m
	f.clk.Advance(5 * time.Minute)
	if n, _ := d.Once(ctx); n != 1 { // +6m: the third attempt, never recorded
		t.Fatalf("sent %d", n)
	}
	if s := f.row(id); s.attempts != 3 || s.deliveredAt != nil || s.gaveUpAt != nil {
		t.Fatalf("after the lost send: %+v", s)
	}
	f.clk.Advance(25*time.Minute - time.Second)
	if n := f.once(d); n != 0 {
		t.Fatal("the lapsed claim was tried again before the third gap ended")
	}
	f.clk.Advance(time.Second)
	if n := f.once(d); n != 1 {
		t.Fatalf("sent %d after the gap", n)
	}
	if s := f.row(id); s.attempts != 4 || s.deliveredAt == nil {
		t.Fatalf("after the fourth attempt: %+v", s)
	}
}

func TestDeliver_B26_TwoDeliverersSendOnce(t *testing.T) {
	f := newFx(t)
	var mu sync.Mutex
	seen := map[string]int{}
	r := newReceiver(t, func(_ int, d delivery) int {
		mu.Lock()
		seen[d.eventID()]++
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		return http.StatusOK
	})
	f.setWebhook(r.URL)
	var ids []uuid.UUID
	for range 6 {
		ids = append(ids, f.event(f.purchase(), "approved", t0))
	}
	var wg sync.WaitGroup
	var sent atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sent.Add(int32(f.once(f.deliverer()))) //nolint:gosec // a small count
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if seen[id.String()] != 1 {
			t.Errorf("event %s was sent %d times, want 1", id, seen[id.String()])
		}
	}
	if sent.Load() != 6 {
		t.Errorf("Once reported %d sends in all, want 6", sent.Load())
	}
}

// ADR 0091: at most two sends at once for one owner, so one slow receiver cannot take every slot.
func TestDeliver_B26_AtMostTwoAtOnceForOneOwner(t *testing.T) {
	f := newFx(t)
	var inflight, peak atomic.Int32
	r := newReceiver(t, func(int, delivery) int {
		n := inflight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(80 * time.Millisecond)
		inflight.Add(-1)
		return http.StatusOK
	})
	f.setWebhook(r.URL)
	for range 6 {
		f.event(f.purchase(), "approved", t0)
	}
	if n := f.once(f.deliverer()); n != 6 {
		t.Fatalf("sent %d, want all 6 in one pass", n)
	}
	if peak.Load() != 2 {
		t.Fatalf("%d sends at once, want 2", peak.Load())
	}
}

func TestDeliver_B26_PurchaseEventsInOrder(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, func(n int, _ delivery) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})
	f.setWebhook(r.URL)
	p := f.purchase()
	first := f.event(p, "approved", t0)
	second := f.event(p, "refunded", t0.Add(time.Second))
	d := f.deliverer()

	f.clk.Advance(2 * time.Second)
	if n := f.once(d); n != 1 {
		t.Fatalf("sent %d, want only the first event while it fails", n)
	}
	f.clk.Advance(time.Minute)
	if n := f.once(d); n != 2 {
		t.Fatalf("sent %d, want the first retried and then the second", n)
	}
	var order []string
	for _, x := range r.deliveries() {
		order = append(order, x.eventID())
	}
	if want := []string{first.String(), first.String(), second.String()}; strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

// ADR 0097: a purchase's events go out in the order they were written, even when the clock that stamped them stepped back.
func TestEvents_B26_DeliveredInSeqOrderWhenClocksDisagree(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, func(n int, _ delivery) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})
	f.setWebhook(r.URL)
	p := f.purchase()
	first := f.event(p, "awaiting_confirmation", t0.Add(time.Second))
	second := f.event(p, "approved", t0)
	d := f.deliverer()

	f.clk.Advance(2 * time.Second)
	if n := f.once(d); n != 1 {
		t.Fatalf("sent %d, want only the first event while it fails", n)
	}
	f.clk.Advance(time.Minute)
	if n := f.once(d); n != 2 {
		t.Fatalf("sent %d, want the first retried and then the second", n)
	}
	var order []string
	for _, x := range r.deliveries() {
		order = append(order, x.eventID())
	}
	if want := []string{first.String(), first.String(), second.String()}; strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v (written order, not clock order)", order, want)
	}
}

// A purchase's event written while the owner had no webhook is never scheduled, so it cannot hold back the events after it.
func TestDeliver_B26_EventWrittenWithoutAWebhookIsNeverScheduledAndBlocksNothing(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, nil)
	p := f.purchase()
	early := f.event(p, "approved", t0)
	if s := f.row(early); s.next != nil {
		t.Fatalf("an event written with no webhook was scheduled: %+v", s)
	}
	f.setWebhook(r.URL)
	later := f.event(p, "refunded", t0.Add(time.Second))
	if s := f.row(later); s.next == nil || !s.next.Equal(t0.Add(time.Second)) {
		t.Fatalf("an event written with a webhook is due at its creation: %+v", s)
	}
	f.clk.Advance(2 * time.Second)
	if n := f.once(f.deliverer()); n != 1 || r.deliveries()[0].eventID() != later.String() {
		t.Fatalf("sent %d; want only the later event", n)
	}
	if s := f.row(early); s.attempts != 0 || s.deliveredAt != nil {
		t.Fatalf("the unscheduled event = %+v", s)
	}
}

func TestDeliver_B26_PendingRowsFollowAChangedWebhook(t *testing.T) {
	f := newFx(t)
	stale := newReceiver(t, nil)
	fresh := newReceiver(t, nil)
	f.setWebhook(stale.URL)
	f.event(f.purchase(), "approved", t0)
	secret := f.setWebhook(fresh.URL)
	f.clk.Advance(time.Second)
	if n := f.once(f.deliverer()); n != 1 || len(stale.deliveries()) != 0 || len(fresh.deliveries()) != 1 {
		t.Fatalf("sent %d, stale got %d, fresh got %d", n, len(stale.deliveries()), len(fresh.deliveries()))
	}
	d := fresh.deliveries()[0]
	m := signatureShape.FindStringSubmatch(d.header.Get("Allowance-Signature"))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(m[1] + "." + string(d.body)))
	if m[2] != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("the pending event was not signed with the new secret")
	}
}

func TestDeliver_B26_RefusedAddressIsAFailedAttemptAndNothingIsSent(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, nil)
	f.setWebhook(r.URL) // 127.0.0.1
	id := f.event(f.purchase(), "approved", t0)
	d := events.NewDeliverer(f.pool, f.clk, f.keys, events.NewClient(false), true)
	if n := f.once(d); n != 1 {
		t.Fatalf("sent %d; a refused connection is still an attempt", n)
	}
	if s := f.row(id); s.attempts != 1 || s.deliveredAt != nil || s.next == nil {
		t.Fatalf("row = %+v", s)
	}
	if len(r.deliveries()) != 0 {
		t.Fatal("the receiver was reached")
	}
}

// ADR 0091: an event pending past 24 hours is given up, not sent.
func TestDeliver_B26_StaleEventIsGivenUpNotSent(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, nil)
	f.setWebhook(r.URL)
	id := f.event(f.purchase(), "approved", t0)
	f.clk.Advance(25 * time.Hour)
	if n := f.once(f.deliverer()); n != 0 || len(r.deliveries()) != 0 {
		t.Fatalf("sent %d to a webhook for an event 25 hours old", n)
	}
	if s := f.row(id); s.gaveUpAt == nil || s.next != nil || s.deliveredAt != nil || s.attempts != 0 {
		t.Fatalf("row = %+v, want given up with no attempt", s)
	}
}

// ADR 0097: an event that passes 24 hours during a pass is given up by a worker that finds nothing to claim, so the
// later event of its purchase it was holding back goes out in the same pass.
func TestDeliver_B26_StaleEventStopsBlockingInTheSamePass(t *testing.T) {
	f := newFx(t)
	ownerB, agentB := f.insertOwnerAndAgent("b@example.com")
	r := newReceiver(t, func(_ int, d delivery) int {
		if d.header.Get("Allowance-Event-Type") == "purchase.declined" { // the other owner's event moves the clock past 24 hours
			f.clk.Advance(2 * time.Second)
		}
		return http.StatusOK
	})
	f.setWebhook(r.URL)
	f.setWebhookFor(ownerB, r.URL)
	p := f.purchase()
	stale := f.event(p, "awaiting_confirmation", t0)
	later := f.event(p, "approved", t0.Add(12*time.Hour))
	if _, err := f.pool.Exec(context.Background(), `update events set next_attempt_at = $2 where id = $1`, stale, t0.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.event(f.purchaseFor(agentB), "declined", t0.Add(24*time.Hour-time.Second))
	f.clk.Advance(24*time.Hour - time.Second) // the stale event is neither due nor past 24 hours when the pass starts

	if n := f.once(f.deliverer()); n != 2 {
		t.Fatalf("sent %d in the pass, want the other owner's event and then the held-back one", n)
	}
	if s := f.row(stale); s.gaveUpAt == nil || s.attempts != 0 {
		t.Fatalf("the stale event = %+v, want given up unsent", s)
	}
	if s := f.row(later); s.deliveredAt == nil {
		t.Fatalf("the held-back event = %+v, want delivered", s)
	}
}

// ADR 0097: a worker waiting while another send is under way wakes on a timer, so an event written in the meantime does not
// wait for that send to end.
func TestDeliver_B26_WaitingWorkerWakesOnTheTimer(t *testing.T) {
	f := newFx(t)
	ownerB, agentB := f.insertOwnerAndAgent("b@example.com")
	gotB := make(chan struct{})
	var once sync.Once
	b := newReceiver(t, func(int, delivery) int { once.Do(func() { close(gotB) }); return http.StatusOK })
	f.setWebhookFor(ownerB, b.URL)
	var waited atomic.Int64
	a := newReceiver(t, func(int, delivery) int {
		time.Sleep(300 * time.Millisecond) // the other workers find nothing and wait
		f.event(f.purchaseFor(agentB), "approved", t0)
		start := time.Now()
		select {
		case <-gotB:
		case <-time.After(5 * time.Second):
		}
		waited.Store(int64(time.Since(start)))
		return http.StatusOK
	})
	f.setWebhook(a.URL)
	f.event(f.purchase(), "approved", t0)

	if n := f.once(f.deliverer()); n != 2 {
		t.Fatalf("sent %d, want 2", n)
	}
	if time.Duration(waited.Load()) >= 5*time.Second {
		t.Fatal("the event written during a send went out only after that send ended")
	}
}

// A webhook saved under a local environment (http) is not sent where http is not allowed, even if the client could reach it.
func TestDeliver_B26_HTTPURLIsNotSentOutsideLocal(t *testing.T) {
	f := newFx(t)
	r := newReceiver(t, nil) // http://127.0.0.1
	f.setWebhook(r.URL)
	id := f.event(f.purchase(), "approved", t0)
	d := events.NewDeliverer(f.pool, f.clk, f.keys, events.NewClient(true), false)
	if n := f.once(d); n != 1 || len(r.deliveries()) != 0 {
		t.Fatalf("sent %d, receiver got %d; the attempt fails and nothing is sent", n, len(r.deliveries()))
	}
	if s := f.row(id); s.attempts != 1 || s.deliveredAt != nil || s.next == nil {
		t.Fatalf("row = %+v", s)
	}
}

// ADR 0091: one owner's slow receiver holds two workers at most, and the others keep taking other owners' events, also
// those written after the pass began.
func TestDeliver_B26_SlowOwnerDoesNotHoldBackAnother(t *testing.T) {
	f := newFx(t)
	ownerB, agentB := f.insertOwnerAndAgent("b@example.com")
	var mu sync.Mutex
	var order []string
	note := func(who string) {
		mu.Lock()
		order = append(order, who)
		mu.Unlock()
	}
	b := newReceiver(t, func(int, delivery) int { note("B"); return http.StatusOK })
	f.setWebhookFor(ownerB, b.URL)
	var once sync.Once
	a := newReceiver(t, func(int, delivery) int {
		note("A")
		once.Do(func() { // an event of B's is written while A's backlog is being sent
			f.event(f.purchaseFor(agentB), "approved", t0)
		})
		time.Sleep(300 * time.Millisecond)
		return http.StatusOK
	})
	f.setWebhook(a.URL)
	for range 6 {
		f.event(f.purchase(), "approved", t0)
	}
	if n := f.once(f.deliverer()); n != 7 {
		t.Fatalf("sent %d, want A's 6 and B's 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	at := -1
	for i, who := range order {
		if who == "B" {
			at = i
		}
	}
	if at < 0 || at >= 5 {
		t.Fatalf("order = %v; B's event must go out before A's backlog is done (among the first five sends)", order)
	}
}

type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// P4 and ADR 0091: the URL and the secret reach no log line and no span, and no trace header reaches the receiver.
func TestDeliver_B26_URLNotInLogsOrSpans(t *testing.T) {
	prevLog, prevTP, prevProp := slog.Default(), otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { slog.SetDefault(prevLog); otel.SetTracerProvider(prevTP); otel.SetTextMapPropagator(prevProp) })
	logs := &logSink{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	f := newFx(t)
	r := newReceiver(t, always(http.StatusInternalServerError))
	hook := r.URL + "/hooks/path-marker-7f3a?token=query-marker-9c1d"
	secret := f.setWebhook(hook)
	f.event(f.purchase(), "approved", t0)
	f.event(f.purchase(), "declined", t0)

	ctx, root := provider.Tracer("test").Start(context.Background(), "a call that is being traced")
	if n, err := f.deliverer().Once(ctx); err != nil || n != 2 { // the receiver answers 500
		t.Fatalf("sent %d, %v", n, err)
	}
	f.clk.Advance(time.Hour)
	if n, err := events.NewDeliverer(f.pool, f.clk, f.keys, events.NewClient(false), true).Once(ctx); err != nil || n != 2 { // refused at connect time
		t.Fatalf("sent %d, %v", n, err)
	}
	root.End()

	for _, d := range r.deliveries() {
		for name := range d.header {
			if strings.EqualFold(name, "traceparent") || strings.EqualFold(name, "tracestate") {
				t.Errorf("the receiver was sent a %s header", name)
			}
		}
	}
	corpus := logs.String()
	for _, s := range rec.Ended() {
		corpus += "\n" + s.Name()
		for _, a := range s.Attributes() {
			corpus += "\n" + string(a.Key) + "=" + a.Value.String()
		}
		for _, e := range s.Events() {
			corpus += "\n" + e.Name
			for _, a := range e.Attributes {
				corpus += "\n" + a.Value.String()
			}
		}
		if s.Name() != "a call that is being traced" {
			t.Errorf("the sender made a span called %q", s.Name())
		}
	}
	for _, marker := range []string{"path-marker-7f3a", "query-marker-9c1d", secret, r.URL, strings.TrimPrefix(r.URL, "http://"), "127.0.0.1"} {
		if strings.Contains(corpus, marker) {
			t.Errorf("a log line or span holds %q:\n%s", marker, corpus)
		}
	}
}
