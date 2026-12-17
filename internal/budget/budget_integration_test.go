//go:build integration

package budget_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/reasons"
)

const unit = 1_000_000 // one USDC in micros

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// fakeBalance is a BalanceReader that records its calls and can fail or block.
type fakeBalance struct {
	mu      sync.Mutex
	balance int64
	err     error
	block   bool
	delay   time.Duration // widens the window between reading the balance and writing the reservation
	calls   int
}

func (f *fakeBalance) Balance(ctx context.Context, _ string) (int64, error) {
	f.mu.Lock()
	f.calls++
	bal, err, block, delay := f.balance, f.err, f.block, f.delay
	f.mu.Unlock()
	time.Sleep(delay)
	if block {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return bal, err
}

func (f *fakeBalance) set(fn func(*fakeBalance)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeBalance) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fataler interface{ Fatal(args ...any) }

type rig struct {
	pool  *pgxpool.Pool
	q     *db.Queries
	clk   *clock.Fake
	bal   *fakeBalance
	svc   *budget.Service
	owner uuid.UUID
}

func newRig(t fataler, pool *pgxpool.Pool) *rig {
	q := db.New(pool)
	owner, err := q.CreateOwner(context.Background(), db.CreateOwnerParams{Email: uuid.NewString() + "@example.com", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(t0)
	bal := &fakeBalance{balance: 1000 * unit}
	return &rig{pool: pool, q: q, clk: clk, bal: bal, svc: budget.NewService(pool, clk, bal), owner: owner.ID}
}

type agentOpts struct {
	per, daily int64
	anySeller  bool
	sellers    []string
	blocked    []string
	status     string
	expires    *time.Time
	// confirmAbove is the owner's confirm setting in micros: nil never asks, 0 always asks, N asks above N.
	confirmAbove *int64
	// ownerHeld stores the agent owner-held: no key reference (ADR 0099).
	ownerHeld bool
}

// agent stores an agent with generous rules and shop.example allowed, unless o says otherwise.
func (r *rig) agent(t fataler, o agentOpts) uuid.UUID {
	ctx := context.Background()
	if o.per == 0 && o.daily == 0 {
		o.per, o.daily = 100*unit, 1000*unit
	}
	if o.sellers == nil {
		o.sellers = []string{"shop.example"}
	}
	u := uuid.New()
	id := u.String()
	ref, custody := &id, "gateway"
	if o.ownerHeld {
		ref, custody = nil, "owner"
	}
	a, err := r.q.CreateAgent(ctx, db.CreateAgentParams{OwnerID: r.owner, Name: "a", KeyHash: u[:], KeyPrefix: "alw_test", WalletAddress: "0x" + u.String(), WalletKeyRef: ref, WalletCustody: custody, ExpiresAt: o.expires})
	if err != nil {
		t.Fatal(err)
	}
	blocked := o.blocked
	if blocked == nil {
		blocked = []string{}
	}
	if _, err := r.q.CreateRules(ctx, db.CreateRulesParams{AgentID: a.ID, PerPurchaseMicro: o.per, DailyMicro: o.daily, AnySeller: o.anySeller, BlockedCategories: blocked}); err != nil {
		t.Fatal(err)
	}
	if o.confirmAbove != nil {
		if _, err := r.q.SetRulesConfirm(ctx, db.SetRulesConfirmParams{AgentID: a.ID, ConfirmAboveMicro: o.confirmAbove}); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range o.sellers {
		if err := r.q.AddAllowedSeller(ctx, db.AddAllowedSellerParams{AgentID: a.ID, Host: h}); err != nil {
			t.Fatal(err)
		}
	}
	if o.status != "" {
		if _, err := r.q.SetAgentStatus(ctx, db.SetAgentStatusParams{ID: a.ID, Status: o.status}); err != nil {
			t.Fatal(err)
		}
	}
	return a.ID
}

var keySeq struct {
	sync.Mutex
	n int
}

func nextKey() string {
	keySeq.Lock()
	defer keySeq.Unlock()
	keySeq.n++
	return fmt.Sprintf("req-%d", keySeq.n)
}

// req is a payment from source: a wallet pays x402 in USDC, a card pays a checkout in USD.
func req(agent uuid.UUID, source string, amount int64) budget.Request {
	r := budget.Request{AgentID: agent, DedupeKey: nextKey(), Rail: "x402", Source: source, SellerHost: "shop.example", Currency: "USDC", AmountMicro: amount}
	if source == "card" {
		r.Rail, r.Currency = "checkout", "USD"
	}
	return r
}

func (r *rig) reserve(t *testing.T, rq budget.Request) budget.Outcome {
	t.Helper()
	out, err := r.svc.Reserve(context.Background(), rq)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	return out
}

func (r *rig) approved(t *testing.T, rq budget.Request) budget.Outcome {
	t.Helper()
	out := r.reserve(t, rq)
	if out.Decline != nil || out.Reservation == nil || out.Purchase.Status != "reserved" {
		t.Fatalf("want approved, got status %s decline %+v", out.Purchase.Status, out.Decline)
	}
	return out
}

func (r *rig) declined(t *testing.T, rq budget.Request, reason reasons.Reason, rule string) *budget.Decline {
	t.Helper()
	out := r.reserve(t, rq)
	d := out.Decline
	if d == nil || out.Reservation != nil || out.Purchase.Status != "declined" || out.Purchase.Reason != string(reason) {
		t.Fatalf("want declined %s, got status %s reservation %v decline %+v", reason, out.Purchase.Status, out.Reservation, d)
	}
	if d.Reason != reason || d.Rule != rule {
		t.Fatalf("decline = %+v, want reason %s rule %s", d, reason, rule)
	}
	return d
}

func (r *rig) used(t *testing.T, agent uuid.UUID, day time.Time) int64 {
	t.Helper()
	u, err := r.q.GetUsage(context.Background(), db.GetUsageParams{AgentID: agent, UsageDate: day})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (r *rig) count(t *testing.T, table string, agent uuid.UUID) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), "select count(*) from "+table+" where agent_id = $1", agent).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *rig) reservationStatus(t *testing.T, purchase uuid.UUID) string {
	t.Helper()
	res, err := r.q.GetReservationByPurchase(context.Background(), purchase)
	if err != nil {
		t.Fatal(err)
	}
	return res.Status
}

func today() time.Time { return time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC) }

func wantValues(t *testing.T, d *budget.Decline, want map[string]int64) {
	t.Helper()
	if !reflect.DeepEqual(d.Values, want) {
		t.Errorf("values = %v, want %v", d.Values, want)
	}
}

// B5, P1: the seller, category and cap rules.

func TestReserve_Frozen(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{status: "frozen"})
	d := r.declined(t, req(a, "card", unit), reasons.AgentFrozen, budget.RuleFrozen)
	wantValues(t, d, map[string]int64{"amount_micro": unit})
	if r.used(t, a, today()) != 0 {
		t.Error("a decline raised the counter")
	}
}

func TestReserve_Expired(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	boundary := t0
	d := r.declined(t, req(r.agent(t, agentOpts{expires: &boundary}), "card", unit), reasons.AgentExpired, budget.RuleExpired)
	if d.Subject != "2026-12-05T12:00:00Z" {
		t.Errorf("subject = %q, want the RFC 3339 expiry", d.Subject)
	}
	justAfter := t0.Add(time.Microsecond) // timestamptz keeps microseconds
	r.approved(t, req(r.agent(t, agentOpts{expires: &justAfter}), "card", unit))
	past := t0.Add(-time.Hour)
	r.declined(t, req(r.agent(t, agentOpts{expires: &past}), "card", unit), reasons.AgentExpired, budget.RuleExpired)
}

func TestReserve_SellerNotAllowed_EmptyListAnySellerOff(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	empty := r.agent(t, agentOpts{sellers: []string{}})
	d := r.declined(t, req(empty, "card", unit), reasons.SellerNotAllowed, budget.RuleAllowedSellers)
	if d.Subject != "shop.example" {
		t.Errorf("subject = %q", d.Subject)
	}

	listed := r.agent(t, agentOpts{})
	other := req(listed, "card", unit)
	other.SellerHost = "other.example"
	r.declined(t, other, reasons.SellerNotAllowed, budget.RuleAllowedSellers)
	mixed := req(listed, "card", unit)
	mixed.SellerHost = "SHOP.Example"
	r.approved(t, mixed)
}

func TestReserve_AnySellerSkipsList(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{anySeller: true, sellers: []string{}})
	rq := req(a, "card", unit)
	rq.SellerHost = "anything.example"
	r.approved(t, rq)
}

func TestReserve_BlockedCategory(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{blocked: []string{"gambling"}})
	rq := req(a, "card", unit)
	rq.Category = "GamBling"
	d := r.declined(t, rq, reasons.SellerNotAllowed, budget.RuleBlockedCategory)
	if d.Subject != "gambling" {
		t.Errorf("subject = %q", d.Subject)
	}
	ok := req(a, "card", unit)
	ok.Category = "books"
	r.approved(t, ok)
}

func TestReserve_EmptyCategoryNotChecked(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{blocked: []string{""}})
	r.approved(t, req(a, "card", unit))
}

func TestReserve_PerPurchaseCap(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{per: 5 * unit, daily: 100 * unit})
	r.approved(t, req(a, "card", 5*unit))
	d := r.declined(t, req(a, "card", 5*unit+1), reasons.LimitExceeded, budget.RulePerPurchaseCap)
	wantValues(t, d, map[string]int64{"amount_micro": 5*unit + 1, "cap_micro": 5 * unit})
	if got := r.used(t, a, today()); got != 5*unit {
		t.Errorf("counter = %d, want only the approved purchase", got)
	}

	zero := r.agent(t, agentOpts{per: 0, daily: 100 * unit})
	r.declined(t, req(zero, "card", 1), reasons.LimitExceeded, budget.RulePerPurchaseCap)
}

// P1: both sources count against one daily limit.
func TestReserve_DailyLimit(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{per: 10 * unit, daily: 10 * unit})
	r.approved(t, req(a, "wallet", 4*unit))
	r.approved(t, req(a, "card", 6*unit)) // exactly reaching the limit passes
	d := r.declined(t, req(a, "card", 1), reasons.LimitExceeded, budget.RuleDailyLimit)
	wantValues(t, d, map[string]int64{"amount_micro": 1, "limit_micro": 10 * unit, "used_micro": 10 * unit})
	r.declined(t, req(a, "wallet", 1), reasons.LimitExceeded, budget.RuleDailyLimit)
	if got := r.used(t, a, today()); got != 10*unit {
		t.Errorf("counter = %d, want %d", got, 10*unit)
	}
}

// P1: a card pays in USD and a wallet in USDC, and both count in micros against the one daily counter.
func TestReserve_CardUSD_WalletUSDC(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{per: 10 * unit, daily: 10 * unit})
	card := r.approved(t, req(a, "card", 6*unit))
	if card.Purchase.Currency != "USD" || card.Purchase.Source != "card" || card.Purchase.Rail != "checkout" {
		t.Fatalf("card purchase = %s %s %s, want USD card checkout", card.Purchase.Currency, card.Purchase.Source, card.Purchase.Rail)
	}
	r.approved(t, req(a, "wallet", 4*unit))
	if got := r.used(t, a, today()); got != 10*unit {
		t.Errorf("counter = %d, want %d: card and wallet share it", got, 10*unit)
	}
	r.declined(t, req(a, "card", 1), reasons.LimitExceeded, budget.RuleDailyLimit)
}

func TestReserve_DailyLimitLoweredBelowUsageDeclinesEverything(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{per: 10 * unit, daily: 10 * unit})
	r.approved(t, req(a, "card", 8*unit))
	if _, err := r.q.UpdateRules(context.Background(), db.UpdateRulesParams{AgentID: a, PerPurchaseMicro: 10 * unit, DailyMicro: 5 * unit, BlockedCategories: []string{}}); err != nil {
		t.Fatal(err)
	}
	r.declined(t, req(a, "card", 1), reasons.LimitExceeded, budget.RuleDailyLimit)
}

// P2: the wallet funds check.

func TestReserve_InsufficientFunds_WalletOnly(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	r.bal.set(func(f *fakeBalance) { f.balance = 3 * unit })

	d := r.declined(t, req(a, "wallet", 4*unit), reasons.InsufficientFunds, budget.RuleFunds)
	wantValues(t, d, map[string]int64{"amount_micro": 4 * unit, "balance_micro": 3 * unit, "reserved_micro": 0, "available_micro": 3 * unit})
	if got := r.used(t, a, today()); got != 0 {
		t.Errorf("counter = %d after the funds decline, want 0", got)
	}
	if got := r.bal.callCount(); got != 1 {
		t.Fatalf("reader calls = %d, want 1", got)
	}

	r.approved(t, req(a, "card", 4*unit))
	if got := r.bal.callCount(); got != 1 {
		t.Errorf("the card source called the balance reader (%d calls)", got)
	}
}

func TestReserve_AvailableIsBalanceMinusOpenReservations(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	r.bal.set(func(f *fakeBalance) { f.balance = 10 * unit })
	r.approved(t, req(a, "wallet", 6*unit))
	d := r.declined(t, req(a, "wallet", 5*unit), reasons.InsufficientFunds, budget.RuleFunds)
	wantValues(t, d, map[string]int64{"amount_micro": 5 * unit, "balance_micro": 10 * unit, "reserved_micro": 6 * unit, "available_micro": 4 * unit})
	r.approved(t, req(a, "wallet", 4*unit))
	if got := r.used(t, a, today()); got != 10*unit {
		t.Errorf("counter = %d, want %d", got, 10*unit)
	}
}

func TestReserve_ReleasedAndCommittedReservationsAreNotOpen(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	r.bal.set(func(f *fakeBalance) { f.balance = 10 * unit })
	ctx := context.Background()

	released := r.agent(t, agentOpts{})
	first := r.approved(t, req(released, "wallet", 6*unit))
	if _, err := r.svc.Release(ctx, first.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	r.approved(t, req(released, "wallet", 10*unit))

	committed := r.agent(t, agentOpts{})
	second := r.approved(t, req(committed, "wallet", 6*unit))
	if _, err := r.svc.Commit(ctx, second.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	// The fake balance has not moved, so the whole balance is visible again: only open reservations are subtracted.
	r.approved(t, req(committed, "wallet", 10*unit))
}

// Records and replays (B6).

func TestReserve_DeclineIsRecordedWithRuleAndValues(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{per: 5 * unit, daily: 100 * unit})
	out := r.reserve(t, req(a, "wallet", 6*unit))

	var status, reason string
	var raw []byte
	if err := r.pool.QueryRow(context.Background(), `select status, reason, raw from purchases where id = $1`, out.Purchase.ID).Scan(&status, &reason, &raw); err != nil {
		t.Fatal(err)
	}
	if status != "declined" || reason != "limit_exceeded" {
		t.Errorf("stored status %q reason %q", status, reason)
	}
	var stored struct {
		Decline budget.Decline `json:"decline"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.Decline, *out.Decline) || stored.Decline.Rule != budget.RulePerPurchaseCap {
		t.Errorf("stored decline %+v, returned %+v", stored.Decline, *out.Decline)
	}
	if n := r.count(t, "reservations", a); n != 0 {
		t.Errorf("%d reservation rows for a decline", n)
	}
}

func TestReserve_DeclineReplayIsIdentical(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{status: "frozen"})
	rq := req(a, "card", unit)
	first := r.reserve(t, rq)
	if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	second := r.reserve(t, rq)
	if !second.Replayed || first.Replayed {
		t.Errorf("replayed flags: first %v second %v", first.Replayed, second.Replayed)
	}
	if second.Purchase.ID != first.Purchase.ID || second.Reservation != nil || !reflect.DeepEqual(first.Decline, second.Decline) {
		t.Errorf("replay differs: %+v vs %+v", first, second)
	}
	if n := r.count(t, "purchases", a); n != 1 {
		t.Errorf("%d purchases, want 1", n)
	}
}

func TestReserve_DuplicateDedupeKeyReturnsSameOutcome(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	rq := req(a, "wallet", 3*unit)
	first := r.approved(t, rq)
	second := r.reserve(t, rq)
	if !second.Replayed || second.Purchase.ID != first.Purchase.ID || second.Reservation == nil || second.Reservation.ID != first.Reservation.ID {
		t.Errorf("replay differs: %+v vs %+v", first, second)
	}
	if got := r.used(t, a, today()); got != 3*unit {
		t.Errorf("counter = %d, want it counted once", got)
	}
	if got := r.bal.callCount(); got != 1 {
		t.Errorf("a replay called the balance reader again (%d calls)", got)
	}

	// The same key for another agent is a different purchase.
	b := r.agent(t, agentOpts{})
	other := rq
	other.AgentID = b
	if got := r.approved(t, other); got.Purchase.ID == first.Purchase.ID || got.Replayed {
		t.Errorf("another agent's request reused the purchase: %+v", got)
	}
}

func TestReserve_Concurrent20SameKeyMakesOnePurchase(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 2))
	a := r.agent(t, agentOpts{})
	rq := req(a, "wallet", 3*unit)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outs := make([]budget.Outcome, 20)
	errs := make([]error, 20)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			outs[i], errs[i] = r.svc.Reserve(ctx, rq)
		}()
	}
	close(start)
	wg.Wait()

	fresh := 0
	for i, out := range outs {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if out.Purchase.ID != outs[0].Purchase.ID {
			t.Errorf("call %d got purchase %s, want %s", i, out.Purchase.ID, outs[0].Purchase.ID)
		}
		if !out.Replayed {
			fresh++
		}
	}
	if fresh != 1 {
		t.Errorf("%d calls made the purchase, want 1", fresh)
	}
	if n := r.count(t, "purchases", a); n != 1 {
		t.Errorf("%d purchases", n)
	}
	if n := r.count(t, "reservations", a); n != 1 {
		t.Errorf("%d reservations", n)
	}
	if got := r.used(t, a, today()); got != 3*unit {
		t.Errorf("counter = %d, want %d", got, 3*unit)
	}
}

// Lifecycle: commit and release.

func TestRelease_LowersCounterOnce(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	a := r.agent(t, agentOpts{})
	keep := r.approved(t, req(a, "card", 2*unit))
	drop := r.approved(t, req(a, "card", 3*unit))

	for i := range 2 {
		status, err := r.svc.Release(ctx, drop.Purchase.ID)
		if err != nil || status != "released" {
			t.Fatalf("release %d: %q, %v", i, status, err)
		}
		if got := r.used(t, a, today()); got != 2*unit {
			t.Fatalf("after release %d the counter is %d, want %d", i, got, 2*unit)
		}
	}
	if got := r.reservationStatus(t, keep.Purchase.ID); got != "reserved" {
		t.Errorf("the other reservation is %q", got)
	}
}

func TestRelease_TwiceAndConcurrent(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a := r.agent(t, agentOpts{})
	r.approved(t, req(a, "card", 2*unit))
	drop := r.approved(t, req(a, "card", 3*unit))

	errs := make([]error, 10)
	statuses := make([]string, 10)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			statuses[i], errs[i] = r.svc.Release(ctx, drop.Purchase.ID)
		}()
	}
	close(start)
	wg.Wait()
	for i := range errs {
		if errs[i] != nil || statuses[i] != "released" {
			t.Errorf("release %d: %q, %v", i, statuses[i], errs[i])
		}
	}
	if got := r.used(t, a, today()); got != 2*unit {
		t.Errorf("counter = %d, want it lowered exactly once to %d", got, 2*unit)
	}
}

func TestCommit_KeepsCounter(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	a := r.agent(t, agentOpts{})
	out := r.approved(t, req(a, "card", 3*unit))
	for i := range 2 {
		status, err := r.svc.Commit(ctx, out.Purchase.ID)
		if err != nil || status != "committed" {
			t.Fatalf("commit %d: %q, %v", i, status, err)
		}
	}
	if got := r.used(t, a, today()); got != 3*unit {
		t.Errorf("counter = %d, want %d", got, 3*unit)
	}
	if got := r.reservationStatus(t, out.Purchase.ID); got != "committed" {
		t.Errorf("reservation is %q", got)
	}
}

func TestCommit_AfterReleaseChangesNothing(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	a := r.agent(t, agentOpts{})
	out := r.approved(t, req(a, "card", 3*unit))
	if _, err := r.svc.Release(ctx, out.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	status, err := r.svc.Commit(ctx, out.Purchase.ID)
	if err != nil || status != "released" {
		t.Fatalf("commit after release: %q, %v", status, err)
	}
	if got := r.reservationStatus(t, out.Purchase.ID); got != "released" {
		t.Errorf("reservation is %q", got)
	}

	other := r.approved(t, req(a, "card", 2*unit))
	if _, err := r.svc.Commit(ctx, other.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	status, err = r.svc.Release(ctx, other.Purchase.ID)
	if err != nil || status != "committed" {
		t.Fatalf("release after commit: %q, %v", status, err)
	}
	if got := r.used(t, a, today()); got != 2*unit {
		t.Errorf("counter = %d, want a committed amount to stay at %d", got, 2*unit)
	}
}

func TestCommitAndRelease_UnknownPurchase(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	if _, err := r.svc.Commit(context.Background(), uuid.New()); !errors.Is(err, budget.ErrNoReservation) {
		t.Errorf("Commit: %v", err)
	}
	if _, err := r.svc.Release(context.Background(), uuid.New()); !errors.Is(err, budget.ErrNoReservation) {
		t.Errorf("Release: %v", err)
	}
}

func TestRelease_UsesReservationsOwnUsageDate(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	r.clk.Advance(11*time.Hour + 30*time.Minute) // 23:30 UTC
	first := r.approved(t, req(a, "card", 3*unit))
	r.clk.Advance(time.Hour) // 00:30 UTC the next day
	r.approved(t, req(a, "card", 2*unit))

	day1, day2 := today(), today().AddDate(0, 0, 1)
	if r.used(t, a, day1) != 3*unit || r.used(t, a, day2) != 2*unit {
		t.Fatalf("counters %d and %d", r.used(t, a, day1), r.used(t, a, day2))
	}
	if _, err := r.svc.Release(context.Background(), first.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	if got1, got2 := r.used(t, a, day1), r.used(t, a, day2); got1 != 0 || got2 != 2*unit {
		t.Errorf("after release: day 1 %d, day 2 %d; want 0 and %d", got1, got2, 2*unit)
	}
}

func TestReserve_UsageDayIsUTCWhateverTheClockZone(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	// 01:00 on 6 December at UTC+14 is 11:00 UTC on 5 December.
	r.clk = clock.NewFake(time.Date(2026, 12, 6, 1, 0, 0, 0, time.FixedZone("UTC+14", 14*3600)))
	r.svc = budget.NewService(r.pool, r.clk, r.bal)
	out := r.approved(t, req(a, "card", unit))
	if !out.Reservation.UsageDate.Equal(today()) || r.used(t, a, today()) != unit {
		t.Errorf("usage date %s, counter %d; want 2026-12-05", out.Reservation.UsageDate, r.used(t, a, today()))
	}
}

// A balance read that fails is an error, not a decline, and leaves nothing behind.

func TestReserve_BalanceReaderError_WritesNothingAndUnlocks(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 2))
	a := r.agent(t, agentOpts{})
	boom := errors.New("rpc down")
	r.bal.set(func(f *fakeBalance) { f.err = boom })

	_, err := r.svc.Reserve(context.Background(), req(a, "wallet", unit))
	if !errors.Is(err, budget.ErrBalanceUnavailable) || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want ErrBalanceUnavailable wrapping the cause", err)
	}
	r.assertNothingWritten(t, a)

	r.bal.set(func(f *fakeBalance) { f.err = nil; f.block = true })
	r.svc.BalanceTimeout = 50 * time.Millisecond
	begin := time.Now()
	_, err = r.svc.Reserve(context.Background(), req(a, "wallet", unit))
	if !errors.Is(err, budget.ErrBalanceUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked reader: err = %v, want ErrBalanceUnavailable wrapping the deadline", err)
	}
	if time.Since(begin) > 5*time.Second {
		t.Errorf("the timeout took %s", time.Since(begin))
	}
	r.assertNothingWritten(t, a)

	r.bal.set(func(f *fakeBalance) { f.block = false })
	r.approved(t, req(a, "wallet", unit))
}

func (r *rig) assertNothingWritten(t *testing.T, a uuid.UUID) {
	t.Helper()
	if r.count(t, "purchases", a) != 0 || r.count(t, "reservations", a) != 0 || r.used(t, a, today()) != 0 {
		t.Errorf("a failed balance read left rows behind: %d purchases, %d reservations, counter %d",
			r.count(t, "purchases", a), r.count(t, "reservations", a), r.used(t, a, today()))
	}
}

func TestReserve_ClosedAgent(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{status: "closed"})
	if _, err := r.svc.Reserve(context.Background(), req(a, "card", unit)); !errors.Is(err, budget.ErrAgentClosed) {
		t.Errorf("err = %v, want ErrAgentClosed", err)
	}
	if n := r.count(t, "purchases", a); n != 0 {
		t.Errorf("%d purchase rows for a closed agent", n)
	}
}

func TestReserve_UnknownAgent(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	if _, err := r.svc.Reserve(context.Background(), req(uuid.New(), "card", unit)); !errors.Is(err, budget.ErrNoAgent) {
		t.Errorf("err = %v, want ErrNoAgent", err)
	}
}

func TestReserve_InvalidAmount(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	for _, amount := range []int64{0, -1} {
		if _, err := r.svc.Reserve(context.Background(), req(a, "card", amount)); !errors.Is(err, budget.ErrInvalidRequest) {
			t.Errorf("amount %d: err = %v, want ErrInvalidRequest", amount, err)
		}
	}
	if n := r.count(t, "purchases", a); n != 0 {
		t.Errorf("%d purchase rows for invalid requests", n)
	}

	huge := r.agent(t, agentOpts{per: math.MaxInt64, daily: math.MaxInt64})
	r.approved(t, req(huge, "card", math.MaxInt64))
	d := r.declined(t, req(huge, "card", 1), reasons.LimitExceeded, budget.RuleDailyLimit)
	wantValues(t, d, map[string]int64{"amount_micro": 1, "limit_micro": math.MaxInt64, "used_micro": math.MaxInt64})
}

func TestReserve_HostAndCategoryAreNormalized(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{blocked: []string{"gambling"}})
	rq := req(a, "card", unit)
	rq.SellerHost = "  Shop.Example "
	out := r.approved(t, rq)
	if out.Purchase.SellerHost != "shop.example" {
		t.Errorf("stored host = %q", out.Purchase.SellerHost)
	}
	blocked := req(a, "card", unit)
	blocked.Category = " GAMBLING "
	if d := r.declined(t, blocked, reasons.SellerNotAllowed, budget.RuleBlockedCategory); d.Subject != "gambling" {
		t.Errorf("subject = %q", d.Subject)
	}
}

// record() writes a purchase and its reservation together; a replay that finds no reservation is a broken invariant.
func TestReserve_ReplayWithoutReservationIsAnError(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	rq := req(a, "card", unit)
	if _, err := r.q.InsertPurchase(context.Background(), db.InsertPurchaseParams{AgentID: a, SellerHost: rq.SellerHost, Rail: rq.Rail,
		Source: rq.Source, DedupeKey: rq.DedupeKey, AmountMicro: rq.AmountMicro, Currency: rq.Currency, Status: "reserved", Raw: []byte("{}"), CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if out, err := r.svc.Reserve(context.Background(), rq); err == nil {
		t.Errorf("got %+v, want an error", out)
	}
}

func TestReserve_CallerCancelIsNotBalanceUnavailable(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 2))
	a := r.agent(t, agentOpts{})
	r.bal.set(func(f *fakeBalance) { f.block = true })
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for r.bal.callCount() == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	_, err := r.svc.Reserve(ctx, req(a, "wallet", unit))
	if !errors.Is(err, context.Canceled) || errors.Is(err, budget.ErrBalanceUnavailable) {
		t.Fatalf("err = %v, want context.Canceled and not ErrBalanceUnavailable", err)
	}
	r.assertNothingWritten(t, a)
}

// Commit races Release on one reservation: whoever wins, every caller reports the final status and the counter
// matches it.
func TestCommitVersusRelease_Concurrent(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a := r.agent(t, agentOpts{})
	for round := range 6 {
		out := r.approved(t, req(a, "card", 3*unit))
		before := r.used(t, a, today()) - 3*unit
		statuses := make([]string, 8)
		errs := make([]error, 8)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range statuses {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if (i+round)%2 == 0 {
					statuses[i], errs[i] = r.svc.Commit(ctx, out.Purchase.ID)
				} else {
					statuses[i], errs[i] = r.svc.Release(ctx, out.Purchase.ID)
				}
			}()
		}
		close(start)
		wg.Wait()

		final := r.reservationStatus(t, out.Purchase.ID)
		for i := range statuses {
			if errs[i] != nil || statuses[i] != final {
				t.Errorf("round %d call %d: %q, %v, want %q", round, i, statuses[i], errs[i], final)
			}
		}
		want := before
		if final == "committed" {
			want += 3 * unit
		}
		if got := r.used(t, a, today()); got != want {
			t.Errorf("round %d: counter = %d after %s, want %d", round, got, final, want)
		}
	}
}

func TestCommit_Concurrent(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a := r.agent(t, agentOpts{})
	out := r.approved(t, req(a, "card", 3*unit))
	statuses := make([]string, 10)
	errs := make([]error, 10)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			statuses[i], errs[i] = r.svc.Commit(ctx, out.Purchase.ID)
		}()
	}
	close(start)
	wg.Wait()
	for i := range statuses {
		if errs[i] != nil || statuses[i] != "committed" {
			t.Errorf("commit %d: %q, %v", i, statuses[i], errs[i])
		}
	}
	if got := r.used(t, a, today()); got != 3*unit {
		t.Errorf("counter = %d, want %d", got, 3*unit)
	}
}

// The settle steps run on the caller's transaction, so they commit and roll back with the caller's own writes.

func TestReleaseIn_RollsBackWithTheCallersTx(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	out := r.approved(t, req(a, "wallet", 3*unit))
	ctx := context.Background()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	status, err := budget.ReleaseIn(ctx, db.New(tx), out.Purchase.ID)
	if err != nil || status != "released" {
		t.Fatalf("ReleaseIn = %q, %v", status, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.reservationStatus(t, out.Purchase.ID); got != "reserved" || r.used(t, a, today()) != 3*unit {
		t.Fatalf("after rollback: reservation %s, counter %d; want reserved and 3000000", got, r.used(t, a, today()))
	}

	tx, err = r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := budget.ReleaseIn(ctx, db.New(tx), out.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.reservationStatus(t, out.Purchase.ID); got != "released" || r.used(t, a, today()) != 0 {
		t.Fatalf("after commit: reservation %s, counter %d; want released and 0", got, r.used(t, a, today()))
	}
}

func TestCommitIn_CommitsOnTheCallersTx(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	out := r.approved(t, req(a, "wallet", 3*unit))
	ctx := context.Background()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	status, err := budget.CommitIn(ctx, db.New(tx), out.Purchase.ID)
	if err != nil || status != "committed" {
		t.Fatalf("CommitIn = %q, %v", status, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.reservationStatus(t, out.Purchase.ID); got != "reserved" {
		t.Fatalf("after rollback the reservation is %s, want reserved", got)
	}
}

func micros(n int64) *int64 { return &n }

// B25: Reserve decides whether the purchase needs the owner's confirmation, under the agent lock, and stores the answer
// on the purchase. A decline never needs one.
func TestReserve_B25_FlagsAPurchaseThatNeedsConfirmation(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	for _, tc := range []struct {
		name         string
		confirmAbove *int64
		amount       int64
		want         bool
	}{
		{"never", nil, 3 * unit, false},
		{"always", micros(0), 1, true},
		{"at the amount", micros(2 * unit), 2 * unit, false},
		{"above the amount", micros(2 * unit), 2*unit + 1, true},
		{"below the amount", micros(2 * unit), unit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := r.agent(t, agentOpts{confirmAbove: tc.confirmAbove})
			rq := req(a, "wallet", tc.amount)
			out := r.approved(t, rq)
			if out.Confirm != tc.want || out.Purchase.NeedsConfirmation != tc.want {
				t.Fatalf("Confirm = %v, NeedsConfirmation = %v, want %v", out.Confirm, out.Purchase.NeedsConfirmation, tc.want)
			}
			if again := r.reserve(t, rq); !again.Replayed || again.Confirm != tc.want {
				t.Errorf("replay: Replayed %v, Confirm %v, want true, %v", again.Replayed, again.Confirm, tc.want)
			}
		})
	}
	t.Run("a decline is never flagged", func(t *testing.T) {
		a := r.agent(t, agentOpts{per: unit, daily: 10 * unit, confirmAbove: micros(0)})
		out := r.reserve(t, req(a, "wallet", 2*unit))
		if out.Decline == nil || out.Confirm || out.Purchase.NeedsConfirmation {
			t.Fatalf("decline %+v, Confirm %v, NeedsConfirmation %v", out.Decline, out.Confirm, out.Purchase.NeedsConfirmation)
		}
	})
}

func markPaying(t *testing.T, r *rig, id uuid.UUID) int64 {
	t.Helper()
	n, err := r.q.MarkPurchasePaying(context.Background(), db.MarkPurchasePayingParams{ID: id, SignedPayment: []byte("sealed"), Raw: []byte("{}"), UpdatedAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// P7: the one statement that moves a purchase to paying refuses a purchase that needs a confirmation and has none, and
// passes it once it has one. A purchase that needs none is unaffected.
func TestMarkPaying_P7_RefusesUnconfirmed(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	a := r.agent(t, agentOpts{confirmAbove: micros(0)})
	waiting := r.approved(t, req(a, "wallet", unit)).Purchase.ID
	if n := markPaying(t, r, waiting); n != 0 {
		t.Fatalf("an unconfirmed reserved purchase went to paying (%d rows)", n)
	}
	if _, err := r.q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: waiting, ConfirmBy: t0.Add(time.Hour), ConfirmState: []byte("state"), Now: t0}); err != nil {
		t.Fatal(err)
	}
	if n := markPaying(t, r, waiting); n != 0 {
		t.Fatalf("a waiting purchase went to paying (%d rows)", n)
	}
	if _, err := r.q.ConfirmPurchase(ctx, db.ConfirmPurchaseParams{ID: waiting, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if n := markPaying(t, r, waiting); n != 1 {
		t.Fatalf("a confirmed purchase did not go to paying (%d rows)", n)
	}

	free := r.approved(t, req(r.agent(t, agentOpts{}), "wallet", unit)).Purchase.ID
	if n := markPaying(t, r, free); n != 1 {
		t.Fatalf("a purchase that needs no confirmation did not go to paying (%d rows)", n)
	}
}

// P8: the same statement refuses a purchase whose agent is frozen, closed or at or past its expiry by the gateway's
// clock, and passes it once the agent is active again or its expiry is still ahead.
func TestMarkPaying_P8_RefusesAnInactiveAgent(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	const (
		setStatus = "update agents set status = $2 where id = $1"
		setExpiry = "update agents set expires_at = $2 where id = $1"
	)
	for _, tc := range []struct {
		name     string
		stop     string
		stopArg  any
		start    string // empty: the agent stays stopped
		startArg any
	}{
		{"frozen", setStatus, "frozen", setStatus, "active"},
		{"closed", setStatus, "closed", "", nil},
		{"expires now", setExpiry, t0, setExpiry, t0.Add(time.Second)},
		{"expired", setExpiry, t0.Add(-time.Hour), "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := r.agent(t, agentOpts{})
			id := r.approved(t, req(a, "wallet", unit)).Purchase.ID
			if _, err := r.pool.Exec(ctx, tc.stop, a, tc.stopArg); err != nil {
				t.Fatal(err)
			}
			if n := markPaying(t, r, id); n != 0 {
				t.Fatalf("a purchase of a %s agent went to paying (%d rows)", tc.name, n)
			}
			if p, err := r.q.GetPurchase(ctx, id); err != nil || p.Status != "reserved" {
				t.Fatalf("the refused purchase: %+v, %v", p, err)
			}
			if tc.start == "" {
				return
			}
			if _, err := r.pool.Exec(ctx, tc.start, a, tc.startArg); err != nil {
				t.Fatal(err)
			}
			if n := markPaying(t, r, id); n != 1 {
				t.Fatalf("a purchase of an agent active again did not go to paying (%d rows)", n)
			}
		})
	}
}

// ADR 0099: an owner-held wallet pays only with the owner's signature, so every purchase from it waits for a
// confirmation, whatever the stored rules say.
func TestReserve_OwnerHeld_AlwaysNeedsConfirmation(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	for _, source := range []string{"wallet", "card"} {
		a := r.agent(t, agentOpts{ownerHeld: true})
		out := r.approved(t, req(a, source, unit))
		if !out.Confirm || !out.Purchase.NeedsConfirmation {
			t.Errorf("%s: Confirm %v, NeedsConfirmation %v; want both, the rules say never", source, out.Confirm, out.Purchase.NeedsConfirmation)
		}
	}
	if out := r.approved(t, req(r.agent(t, agentOpts{}), "wallet", unit)); out.Confirm {
		t.Error("a gateway-held agent whose rules say never was asked to confirm")
	}
}
