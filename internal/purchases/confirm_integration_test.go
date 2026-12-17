//go:build integration

package purchases_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest/ownersign"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/x402"
)

// B25, P7: a purchase that needs the owner's confirmation waits with its reservation, and nothing is signed or paid
// until the owner confirms it.

func always() *int64 { n := int64(0); return &n }

func (r *rig) confirmAt(owner, id uuid.UUID, now time.Time) error {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := purchases.ConfirmIn(ctx, db.New(tx), now, owner, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// confirm is the owner's yes at the fake clock's time.
func (r *rig) confirm(id uuid.UUID) error { return r.confirmAt(r.owner, id, r.clk.Now()) }

// confirmSigned is the owner's yes with a signature, at the fake clock's time.
func (r *rig) confirmSigned(id uuid.UUID, validBefore int64, sig string) error {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := r.svc.ConfirmSignedIn(ctx, db.New(tx), r.clk.Now(), r.owner, id, validBefore, sig); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// paymentToSign is the typed data the owner reads for a waiting purchase, at the fake clock's time.
func (r *rig) paymentToSign(id uuid.UUID) []byte {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	td, err := r.svc.PaymentToSign(ctx, db.New(tx), r.clk.Now(), r.owner, id)
	if err != nil {
		r.t.Fatalf("PaymentToSign: %v", err)
	}
	raw, err := json.Marshal(td)
	if err != nil {
		r.t.Fatal(err)
	}
	return raw
}

// ownerSigns reads the payment of a's purchase, lets edit change its message, and signs it with a's owner key. It
// returns the message's validBefore and the signature.
func (r *rig) ownerSigns(a db.Agent, id uuid.UUID, edit func(msg map[string]any)) (int64, string) {
	r.t.Helper()
	return signTypedData(r.t, r.ownerKey(a), r.paymentToSign(id), edit)
}

func signTypedData(t *testing.T, key *ecdsa.PrivateKey, typed []byte, edit func(msg map[string]any)) (int64, string) {
	t.Helper()
	var td map[string]any
	if err := json.Unmarshal(typed, &td); err != nil {
		t.Fatal(err)
	}
	msg := td["message"].(map[string]any)
	if edit != nil {
		edit(msg)
	}
	validBefore, err := strconv.ParseInt(msg["validBefore"].(string), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(td)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := ownersign.SignTypedData(key, raw)
	if err != nil {
		t.Fatal(err)
	}
	return validBefore, sig
}

func (r *rig) reject(id uuid.UUID) error {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := purchases.RejectIn(ctx, db.New(tx), r.clk.Now(), r.owner, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *rig) resume(id uuid.UUID) {
	r.t.Helper()
	r.syncClock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := r.svc.Resume(ctx, id); err != nil {
		r.t.Fatalf("Resume: %v", err)
	}
}

// parked pays once and expects the purchase to be waiting.
func (r *rig) parked(a db.Agent, url, requestID string) purchases.Result {
	r.t.Helper()
	res := r.pay(a, url, requestID)
	if res.Status != "awaiting_confirmation" || res.PurchaseID == uuid.Nil {
		r.t.Fatalf("result = %+v, want awaiting_confirmation", res)
	}
	return res
}

type confirmRow struct {
	Status, Reason                  string
	NeedsConfirmation               bool
	ConfirmedAt, ConfirmBy          *time.Time
	UpdatedAt                       time.Time
	HasSignedPayment, HasConfirmSet bool
	Raw                             string
}

func (r *rig) confirmRow(id uuid.UUID) confirmRow {
	r.t.Helper()
	var c confirmRow
	err := r.pool.QueryRow(context.Background(),
		`select status, reason, needs_confirmation, confirmed_at, confirm_by, updated_at, signed_payment is not null, confirm_state is not null, raw::text
		 from purchases where id = $1`, id).
		Scan(&c.Status, &c.Reason, &c.NeedsConfirmation, &c.ConfirmedAt, &c.ConfirmBy, &c.UpdatedAt, &c.HasSignedPayment, &c.HasConfirmSet, &c.Raw)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func (r *rig) reservationOf(id uuid.UUID) string {
	r.t.Helper()
	var s string
	if err := r.pool.QueryRow(context.Background(), "select status from reservations where purchase_id = $1", id).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func wantTypes(t *testing.T, r *rig, id uuid.UUID, want ...string) {
	t.Helper()
	if got := eventTypes(t, r.pool, id); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestPay_B25_WaitsAndReplaysTheWaitingResult(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})

	first := r.parked(a, s.url("/nft/1"), "wait-1")
	if first.Reason != "" || first.Retryable || first.Amount != "1.50" || first.Source != "wallet" ||
		!strings.Contains(first.Message, "same request ID") || !strings.Contains(first.Message, "confirm") {
		t.Fatalf("result = %+v", first)
	}
	c := r.confirmRow(first.PurchaseID)
	if c.Status != "awaiting_confirmation" || !c.NeedsConfirmation || c.ConfirmedAt != nil || c.HasSignedPayment || !c.HasConfirmSet ||
		c.ConfirmBy == nil || !c.ConfirmBy.Equal(r.clk.Now().Add(15*time.Minute)) {
		t.Fatalf("row = %+v, now %s", c, r.clk.Now())
	}
	if r.reservationOf(first.PurchaseID) != "reserved" || r.used(a) != 1_500_000 || s.signed.Load() != 0 {
		t.Fatalf("reservation %s, counter %d, signed %d", r.reservationOf(first.PurchaseID), r.used(a), s.signed.Load())
	}
	// The agent's request body and the seller's address stay out of the purchase's own detail and are sealed.
	if strings.Contains(c.Raw, "nft/1") || strings.Contains(c.Raw, payTo.Hex()) {
		t.Errorf("the resume state is in the purchase detail: %s", c.Raw)
	}
	var state []byte
	if err := r.pool.QueryRow(context.Background(), "select confirm_state from purchases where id = $1", first.PurchaseID).Scan(&state); err != nil || strings.Contains(string(state), "nft/1") {
		t.Errorf("the resume state is not sealed: %v", err)
	}
	wantTypes(t, r, first.PurchaseID, "purchase.awaiting_confirmation")

	probes := s.probes.Load()
	if again := r.pay(a, s.url("/nft/1"), "wait-1"); !reflect.DeepEqual(again, first) {
		t.Fatalf("replay differs:\n first  %+v\n replay %+v", first, again)
	}
	if s.probes.Load() != probes || r.purchaseCount(a) != 1 || r.reservationCount(a) != 1 {
		t.Fatalf("a replay reached the seller or made a second purchase")
	}

	if err := r.confirm(first.PurchaseID); err != nil {
		t.Fatal(err)
	}
	if c := r.confirmRow(first.PurchaseID); c.Status != "reserved" || c.ConfirmedAt == nil || !c.UpdatedAt.Equal(r.clk.Now()) || c.HasSignedPayment {
		t.Fatalf("after the confirm: %+v", c)
	}
	r.resume(first.PurchaseID)
	final := r.pay(a, s.url("/nft/1"), "wait-1")
	if final.Status != "approved" || final.PaymentRef != s.txHash() || final.PurchaseID != first.PurchaseID {
		t.Fatalf("after the confirm: %+v", final)
	}
	if s.signed.Load() != 1 || r.onChain(a) != 10*unit-1_500_000 || r.used(a) != 1_500_000 || r.reservationOf(first.PurchaseID) != "committed" {
		t.Fatalf("signed %d, wallet %d, counter %d, reservation %s", s.signed.Load(), r.onChain(a), r.used(a), r.reservationOf(first.PurchaseID))
	}
	wantTypes(t, r, first.PurchaseID, "purchase.awaiting_confirmation", "purchase.approved")

	r.resume(first.PurchaseID) // a second start finds nothing to resume
	if s.signed.Load() != 1 || r.purchaseCount(a) != 1 {
		t.Fatalf("a second Resume paid again")
	}
	if c := r.confirmRow(first.PurchaseID); c.HasConfirmSet {
		t.Error("the sealed resume state outlived the purchase's wait")
	}
}

// The wait stays the same for a purchase at the threshold and is entered only above it.
func TestPay_B25_AboveThreshold(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	threshold := int64(1_500_000)
	a := r.agent(agentOpts{confirmAbove: &threshold})

	if res := r.pay(a, s.url("/nft/1"), "at"); res.Status != "approved" {
		t.Fatalf("a purchase at the threshold: %+v", res)
	}
	s.setOption(func(o *x402.Requirements) { o.Amount = "1500001" })
	if res := r.pay(a, s.url("/nft/2"), "above"); res.Status != "awaiting_confirmation" {
		t.Fatalf("a purchase above the threshold: %+v", res)
	}
	if s.signed.Load() != 1 {
		t.Fatalf("signed %d, want only the purchase at the threshold", s.signed.Load())
	}
}

// The reservation of a waiting purchase counts against the daily limit and against the wallet.
func TestPay_B25_LimitsHoldWhileWaiting(t *testing.T) {
	t.Run("daily limit", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{confirmAbove: always(), daily: 3 * unit})
		first := r.parked(a, s.url("/nft/1"), "d-1")
		r.parked(a, s.url("/nft/2"), "d-2")
		res := r.pay(a, s.url("/nft/3"), "d-3")
		if res.Status != "declined" || res.Reason != reasons.LimitExceeded {
			t.Fatalf("a third purchase against a full daily limit: %+v", res)
		}
		if err := r.reject(first.PurchaseID); err != nil {
			t.Fatal(err)
		}
		if res := r.pay(a, s.url("/nft/3"), "d-4"); res.Status != "awaiting_confirmation" {
			t.Fatalf("after the first was rejected: %+v", res)
		}
	})
	t.Run("wallet", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{confirmAbove: always(), mint: 2 * unit})
		r.parked(a, s.url("/nft/1"), "w-1")
		res := r.pay(a, s.url("/nft/2"), "w-2")
		if res.Status != "declined" || res.Reason != reasons.InsufficientFunds {
			t.Fatalf("a second purchase against a wallet the first one has reserved: %+v", res)
		}
	})
}

// P7: with confirm always, neither a replay, twenty calls at once, nor a reconciler pass signs or pays anything. The
// seller hears no paid request and no signature is stored until a confirm.
func TestP7_NeverPaidWithoutConfirmation(t *testing.T) {
	r := newRigOn(t, dbtest.NewLimited(t, 4))
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always(), per: 2 * unit, daily: 100 * unit, mint: 100 * unit})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	nothingPaid := func(when string) {
		t.Helper()
		if s.signed.Load() != 0 || len(s.sawSignatures()) != 0 || r.chain.signCount() != 0 {
			t.Fatalf("%s: a payment was signed (%d times) or the seller received one", when, r.chain.signCount())
		}
		if n := dbtest.Count(t, r.pool, "select count(*) from purchases where agent_id = $1 and (signed_payment is not null or status in ('paying', 'approved'))", a.ID); n != 0 {
			t.Fatalf("%s: %d purchases hold a signature or were paid", when, n)
		}
	}

	r.syncClock()
	results := make([]purchases.Result, 20)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			results[i], err = r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "p7-1"})
			if err != nil {
				t.Errorf("Pay: %v", err)
			}
		}()
	}
	wg.Wait()
	waiting := results[0]
	for i, res := range results {
		if res.Status != "awaiting_confirmation" || res.PurchaseID == uuid.Nil || res.PurchaseID != waiting.PurchaseID {
			t.Fatalf("call %d: %+v", i, res)
		}
	}
	nothingPaid("after twenty calls with one request ID")

	// A purchase that was reserved but never parked is expired by the reconciler, never paid.
	unparked, err := r.budget.Reserve(ctx, budget.Request{AgentID: a.ID, DedupeKey: "p7-unparked", Rail: "x402", Source: "wallet", SellerHost: "localhost", Currency: "USDC", AmountMicro: unit})
	if err != nil || !unparked.Confirm {
		t.Fatalf("Reserve: %+v, %v", unparked, err)
	}
	r.touch(a, "p7-unparked")

	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: fmt.Sprintf("p7-many-%d", i)})
			if err != nil || res.Status != "awaiting_confirmation" {
				t.Errorf("Pay %d: %+v, %v", i, res, err)
			}
		}()
	}
	wg.Wait()
	nothingPaid("after twenty calls with twenty request IDs")

	for _, step := range []time.Duration{time.Minute, 5 * time.Minute, 8 * time.Minute} {
		r.clk.Advance(step)
		if err := r.rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
		nothingPaid("after a reconciler pass")
	}
	if n := dbtest.Count(t, r.pool, "select count(*) from purchases where agent_id = $1 and status = 'awaiting_confirmation'", a.ID); n != 21 {
		t.Fatalf("%d purchases are waiting, want 21", n)
	}

	if c := r.confirmRow(unparked.Purchase.ID); c.Status != "expired" || c.HasSignedPayment {
		t.Fatalf("an unparked purchase: %+v", c)
	}
	// Resume does nothing for a purchase nobody confirmed.
	if err := r.svc.Resume(ctx, waiting.PurchaseID); err != nil {
		t.Fatal(err)
	}
	nothingPaid("after a Resume of a purchase that was not confirmed")

	probes := s.probes.Load()
	if err := r.confirm(waiting.PurchaseID); err != nil {
		t.Fatal(err)
	}
	r.resume(waiting.PurchaseID)
	if s.signed.Load() != 1 || s.probes.Load() != probes+1 || r.chain.signCount() != 1 {
		t.Fatalf("after the confirm: %d signed, %d probes (was %d)", s.signed.Load(), s.probes.Load(), probes)
	}
}

// A confirm, a reject and the reconciler's expiry race for one waiting purchase: one wins and the rest are refused.
func TestConfirmRejectExpire_B25_OneWinner(t *testing.T) {
	r := newRigOn(t, dbtest.NewLimited(t, 4))
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always(), daily: 100 * unit, mint: 100 * unit})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for round := range 6 {
		res := r.parked(a, s.url("/nft/1"), "race-"+string(rune('a'+round)))
		id := res.PurchaseID
		by := *r.confirmRow(id).ConfirmBy
		r.clk.Advance(by.Add(time.Second).Sub(r.clk.Now()))
		// The reconciler's clock is past the wait while the owner's calls were made just before it: each side sees
		// its own time, so each may win, and only the compare-and-set decides.
		wins := make([]error, 8)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range wins {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				switch i % 4 {
				case 0, 1:
					wins[i] = r.confirmAt(r.owner, id, by.Add(-time.Second))
				case 2:
					wins[i] = r.rejectAt(id, by.Add(-time.Second))
				default:
					if err := r.rec.Once(ctx); err != nil {
						t.Errorf("Once: %v", err)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		won := 0
		for i, err := range wins {
			switch {
			case err == nil && i%4 != 3:
				won++
			case err != nil && !errors.Is(err, purchases.ErrNotWaiting):
				t.Fatalf("round %d call %d: %v", round, i, err)
			}
		}
		c := r.confirmRow(id)
		switch {
		case c.Status == "reserved" && c.ConfirmedAt != nil:
			if won != 1 || r.reservationOf(id) != "reserved" {
				t.Fatalf("round %d: confirmed, but %d winners and reservation %s", round, won, r.reservationOf(id))
			}
			wantTypes(t, r, id, "purchase.awaiting_confirmation")
			// The winner's payment is not started here: put the purchase away so the books close.
			if _, err := r.pool.Exec(ctx, "update purchases set status = 'expired' where id = $1", id); err != nil {
				t.Fatal(err)
			}
			if _, err := r.budget.Release(ctx, id); err != nil {
				t.Fatal(err)
			}
		case c.Status == "declined" && c.Reason == string(reasons.ConfirmationRejected):
			if won != 1 || r.reservationOf(id) != "released" {
				t.Fatalf("round %d: rejected, but %d winners and reservation %s", round, won, r.reservationOf(id))
			}
			wantTypes(t, r, id, "purchase.awaiting_confirmation", "purchase.declined")
		case c.Status == "declined" && c.Reason == string(reasons.ConfirmationExpired):
			if won != 0 || r.reservationOf(id) != "released" {
				t.Fatalf("round %d: expired, but %d owner calls also won and reservation %s", round, won, r.reservationOf(id))
			}
			wantTypes(t, r, id, "purchase.awaiting_confirmation", "purchase.declined")
		default:
			t.Fatalf("round %d: ended as %+v", round, c)
		}
		if s.signed.Load() != 0 {
			t.Fatalf("round %d: a payment was sent", round)
		}
	}
}

func (r *rig) rejectAt(id uuid.UUID, now time.Time) error {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := purchases.RejectIn(ctx, db.New(tx), now, r.owner, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func TestConfirm_B25_FrozenAgentRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(r *rig, a db.Agent)
	}{
		{"frozen", func(r *rig, a db.Agent) {
			if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: "frozen"}); err != nil {
				r.t.Fatal(err)
			}
		}},
		{"closed", func(r *rig, a db.Agent) {
			if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: "closed"}); err != nil {
				r.t.Fatal(err)
			}
		}},
		{"expired", func(r *rig, a db.Agent) { r.clk.Advance(11 * time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			expires := r.clk.Now().Add(10 * time.Minute)
			a := r.agent(agentOpts{confirmAbove: always(), expires: &expires})
			res := r.parked(a, s.url("/nft/1"), "frozen-1")
			tc.block(r, a)
			if err := r.confirm(res.PurchaseID); !errors.Is(err, purchases.ErrAgentNotActive) {
				t.Fatalf("confirm = %v, want ErrAgentNotActive", err)
			}
			if c := r.confirmRow(res.PurchaseID); c.Status != "awaiting_confirmation" || c.ConfirmedAt != nil {
				t.Fatalf("the purchase did not keep waiting: %+v", c)
			}
		})
	}
	t.Run("a frozen agent's purchase can still be rejected", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{confirmAbove: always()})
		res := r.parked(a, s.url("/nft/1"), "frozen-2")
		if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: "frozen"}); err != nil {
			t.Fatal(err)
		}
		if err := r.reject(res.PurchaseID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unfrozen again, the confirm goes through", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{confirmAbove: always()})
		res := r.parked(a, s.url("/nft/1"), "frozen-3")
		for _, status := range []string{"frozen", "active"} {
			if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: status}); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.confirm(res.PurchaseID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestConfirm_B25_PastDeadlineRefused(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	res := r.parked(a, s.url("/nft/1"), "late-1")
	r.clk.Advance(15*time.Minute - time.Second)
	if err := r.confirm(res.PurchaseID); err != nil { // one second before the deadline still works
		t.Fatal(err)
	}
	late := r.parked(a, s.url("/nft/2"), "late-2")
	r.clk.Advance(15 * time.Minute) // exactly the deadline is past it
	if err := r.confirm(late.PurchaseID); !errors.Is(err, purchases.ErrNotWaiting) {
		t.Fatalf("confirm at the deadline = %v, want ErrNotWaiting", err)
	}
	if err := r.reject(late.PurchaseID); !errors.Is(err, purchases.ErrNotWaiting) {
		t.Fatalf("reject at the deadline = %v, want ErrNotWaiting", err)
	}
	if c := r.confirmRow(late.PurchaseID); c.Status != "awaiting_confirmation" {
		t.Fatalf("the refusals changed the purchase: %+v", c)
	}
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := r.confirmRow(late.PurchaseID); c.Status != "declined" || c.Reason != string(reasons.ConfirmationExpired) {
		t.Fatalf("after the reconciler: %+v", c)
	}
	// The one confirmed before the deadline is no longer waiting, so a second confirm or a reject is refused.
	if err := r.confirm(res.PurchaseID); !errors.Is(err, purchases.ErrNotWaiting) {
		t.Fatalf("a second confirm = %v", err)
	}
	if err := r.reject(res.PurchaseID); !errors.Is(err, purchases.ErrNotWaiting) {
		t.Fatalf("a reject after a confirm = %v", err)
	}
}

func TestConfirm_B25_AnotherOwnersPurchaseIs404(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	res := r.parked(a, s.url("/nft/1"), "mine-1")
	other, err := r.q.CreateOwner(context.Background(), db.CreateOwnerParams{Email: uuid.NewString() + "@example.com", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.confirmAt(other.ID, res.PurchaseID, r.clk.Now()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another owner's confirm = %v, want no rows", err)
	}
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := purchases.RejectIn(ctx, db.New(tx), r.clk.Now(), other.ID, res.PurchaseID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another owner's reject = %v, want no rows", err)
	}
	if c := r.confirmRow(res.PurchaseID); c.Status != "awaiting_confirmation" {
		t.Fatalf("the purchase changed: %+v", c)
	}
}

// Confirming refreshes the purchase's updated_at, so the reconciler, which expires a reserved purchase two minutes
// after its last change, does not expire it while its payment starts.
func TestConfirm_B25_NotExpiredByTheReconcilerMidPayment(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	res := r.parked(a, s.url("/nft/1"), "mid-1")
	r.clk.Advance(14 * time.Minute)
	if err := r.confirm(res.PurchaseID); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(90 * time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := r.confirmRow(res.PurchaseID); c.Status != "reserved" || c.ConfirmedAt == nil {
		t.Fatalf("the reconciler took a purchase that was confirmed 90 seconds ago: %+v", c)
	}
	r.clk.Advance(time.Minute) // two and a half minutes after the confirm, nobody paid it: now it goes
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := r.confirmRow(res.PurchaseID); c.Status != "expired" {
		t.Fatalf("a confirmed purchase nobody paid: %+v", c)
	}
}

func TestResume_B25_TermsChangedDeclines(t *testing.T) {
	other := common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	for _, tc := range []struct {
		name   string
		change func(s *testSeller)
	}{
		{"the amount", func(s *testSeller) { s.setOption(func(o *x402.Requirements) { o.Amount = "1500001" }) }},
		{"a lower amount", func(s *testSeller) { s.setOption(func(o *x402.Requirements) { o.Amount = "1000000" }) }},
		{"the payee", func(s *testSeller) { s.setOption(func(o *x402.Requirements) { o.PayTo = other.Hex() }) }},
		{"no longer asks for payment", func(s *testSeller) { s.setMode(modeNo402) }},
		{"a 402 with no offer", func(s *testSeller) { s.setMode(mode402NoHeader) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{confirmAbove: always()})
			res := r.parked(a, s.url("/nft/1"), "terms-1")
			tc.change(s)
			if err := r.confirm(res.PurchaseID); err != nil {
				t.Fatal(err)
			}
			r.resume(res.PurchaseID)

			final := r.pay(a, s.url("/nft/1"), "terms-1")
			if final.Status != "declined" || final.Reason != reasons.SellerTermsChanged || !final.Retryable || final.SellerResponse != nil ||
				!strings.Contains(final.Message, "offer changed") || !strings.Contains(final.Message, "new request ID") {
				t.Fatalf("result = %+v", final)
			}
			c := r.confirmRow(res.PurchaseID)
			if c.Status != "declined" || c.HasSignedPayment || strings.Contains(c.Raw, "seller_response") || r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 0 {
				t.Fatalf("row %+v, reservation %s, counter %d", c, r.reservationOf(res.PurchaseID), r.used(a))
			}
			if s.signed.Load() != 0 {
				t.Fatalf("a payment was sent to a seller whose terms changed")
			}
			wantTypes(t, r, res.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
		})
	}
}

func TestResume_B25_SellerDownDeclinesRetryable(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	res := r.parked(a, s.url("/nft/1"), "down-1")
	if err := r.confirm(res.PurchaseID); err != nil {
		t.Fatal(err)
	}
	s.srv.Close()
	r.resume(res.PurchaseID)

	final := r.pay(a, s.url("/nft/1"), "down-1")
	if final.Status != "declined" || final.Reason != reasons.SellerError || !final.Retryable {
		t.Fatalf("result = %+v", final)
	}
	if r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 0 {
		t.Fatalf("reservation %s, counter %d", r.reservationOf(res.PurchaseID), r.used(a))
	}
}

func TestReconciler_B25_ExpiresWaitingPurchases(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always(), daily: 100 * unit})
	first := r.parked(a, s.url("/nft/1"), "exp-1")
	r.clk.Advance(10 * time.Minute)
	second := r.parked(a, s.url("/nft/2"), "exp-2")

	r.clk.Advance(5*time.Minute - time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := r.confirmRow(first.PurchaseID); c.Status != "awaiting_confirmation" {
		t.Fatalf("a purchase one second before its deadline: %+v", c)
	}
	r.clk.Advance(time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := r.confirmRow(first.PurchaseID)
	if c.Status != "declined" || c.Reason != string(reasons.ConfirmationExpired) || c.HasConfirmSet || r.reservationOf(first.PurchaseID) != "released" {
		t.Fatalf("the first: %+v, reservation %s", c, r.reservationOf(first.PurchaseID))
	}
	if c := r.confirmRow(second.PurchaseID); c.Status != "awaiting_confirmation" || r.used(a) != 1_500_000 {
		t.Fatalf("the second, ten minutes from its deadline, was touched: %+v, counter %d", c, r.used(a))
	}
	wantTypes(t, r, first.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
	if err := r.rec.Once(context.Background()); err != nil { // a second pass changes nothing
		t.Fatal(err)
	}
	wantTypes(t, r, first.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")

	final := r.pay(a, s.url("/nft/1"), "exp-1")
	if final.Status != "declined" || final.Reason != reasons.ConfirmationExpired || !final.Retryable || !strings.Contains(final.Message, "new request ID") {
		t.Fatalf("the agent's replay: %+v", final)
	}
	var raw struct{ Decline *budget.Decline }
	if err := json.Unmarshal([]byte(r.confirmRow(first.PurchaseID).Raw), &raw); err != nil || raw.Decline == nil || raw.Decline.Reason != reasons.ConfirmationExpired {
		t.Fatalf("detail = %s (%v)", r.confirmRow(first.PurchaseID).Raw, err)
	}
}

func TestReject_B25_DeclinesAndReleases(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	res := r.parked(a, s.url("/nft/1"), "rej-1")
	if err := r.reject(res.PurchaseID); err != nil {
		t.Fatal(err)
	}
	final := r.pay(a, s.url("/nft/1"), "rej-1")
	if final.Status != "declined" || final.Reason != reasons.ConfirmationRejected || final.Retryable {
		t.Fatalf("result = %+v", final)
	}
	if r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 0 || s.signed.Load() != 0 {
		t.Fatalf("reservation %s, counter %d", r.reservationOf(res.PurchaseID), r.used(a))
	}
	wantTypes(t, r, res.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
	if err := r.reject(res.PurchaseID); !errors.Is(err, purchases.ErrNotWaiting) {
		t.Fatalf("a second reject = %v", err)
	}
	if err := r.confirm(res.PurchaseID); !errors.Is(err, purchases.ErrNotWaiting) {
		t.Fatalf("a confirm after a reject = %v", err)
	}
}

// Closing an agent rejects its waiting purchases in the same transaction, so a closed agent holds no reservation for a
// purchase that can never be paid.
func TestRejectWaiting_B25_ClosingAnAgentRejectsItsWaitingPurchases(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always(), daily: 100 * unit})
	b := r.agent(agentOpts{confirmAbove: always()})
	one := r.parked(a, s.url("/nft/1"), "close-1")
	two := r.parked(a, s.url("/nft/2"), "close-2")
	other := r.parked(b, s.url("/nft/1"), "close-3")

	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := db.New(tx)
	if _, err := q.SetAgentStatus(ctx, db.SetAgentStatusParams{ID: a.ID, Status: "closed"}); err != nil {
		t.Fatal(err)
	}
	if err := purchases.RejectWaitingIn(ctx, q, r.clk.Now(), a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil { // a rolled-back close rejects nothing
		t.Fatal(err)
	}
	if c := r.confirmRow(one.PurchaseID); c.Status != "awaiting_confirmation" {
		t.Fatalf("a rolled-back close changed a purchase: %+v", c)
	}
	wantTypes(t, r, one.PurchaseID, "purchase.awaiting_confirmation")

	tx, err = r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q = db.New(tx)
	if err := purchases.RejectWaitingIn(ctx, q, r.clk.Now(), a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{one.PurchaseID, two.PurchaseID} {
		if c := r.confirmRow(id); c.Status != "declined" || c.Reason != string(reasons.ConfirmationRejected) || r.reservationOf(id) != "released" {
			t.Fatalf("purchase %s: %+v, reservation %s", id, c, r.reservationOf(id))
		}
		wantTypes(t, r, id, "purchase.awaiting_confirmation", "purchase.declined")
	}
	if c := r.confirmRow(other.PurchaseID); c.Status != "awaiting_confirmation" || r.used(a) != 0 {
		t.Fatalf("another agent's purchase: %+v, counter %d", c, r.used(a))
	}
}

// A purchase reserved before its agent was closed and parked after waits for a confirmation nobody can give: the close
// could not see it. The agent cannot confirm it, and the reconciler's next pass rejects it, so it is never paid.
func TestPay_B25_AClosedAgentsParkedPurchaseIsRejectedByTheReconciler(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	// The close commits together with the reserve, as one that came in just after it would: the purchase is reserved
	// for a closed agent, and only the reconciler can still stop it from waiting.
	for _, stmt := range []string{
		`create function close_agent() returns trigger language plpgsql as 'begin update agents set status = ''closed'' where id = new.agent_id; return new; end'`,
		`create trigger close_agent after insert on purchases for each row execute function close_agent()`,
	} {
		if _, err := r.pool.Exec(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	res := r.pay(a, s.url("/nft/1"), "closed-before-park")
	if res.Status != "awaiting_confirmation" || res.PurchaseID == uuid.Nil {
		t.Fatalf("result %+v, want the purchase parked", res)
	}
	if err := r.confirm(res.PurchaseID); !errors.Is(err, purchases.ErrAgentNotActive) {
		t.Fatalf("confirm = %v, want ErrAgentNotActive", err)
	}
	if err := r.rec.Once(context.Background()); err != nil { // the wait has not run out: the agent's closing is the reason
		t.Fatal(err)
	}
	c := r.confirmRow(res.PurchaseID)
	if c.Status != "declined" || c.Reason != string(reasons.ConfirmationRejected) || c.HasConfirmSet || c.HasSignedPayment || r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 0 {
		t.Fatalf("row %+v, reservation %s, counter %d", c, r.reservationOf(res.PurchaseID), r.used(a))
	}
	wantTypes(t, r, res.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
	if err := r.rec.Once(context.Background()); err != nil { // a second pass changes nothing
		t.Fatal(err)
	}
	wantTypes(t, r, res.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
	if final := r.pay(a, s.url("/nft/1"), "closed-before-park"); final.Status != "declined" || final.Reason != reasons.ConfirmationRejected || final.Retryable {
		t.Fatalf("the agent's replay: %+v", final)
	}
	if r.chain.signCount() != 0 || s.signed.Load() != 0 {
		t.Fatalf("%d signatures, %d signed requests", r.chain.signCount(), s.signed.Load())
	}
}

// refuseParks makes the database refuse the update that parks a purchase, as a failing connection would.
func refuseParks(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, stmt := range []string{
		`create function refuse_park() returns trigger language plpgsql as 'begin raise exception ''park refused''; end'`,
		`create trigger refuse_park before update on purchases for each row when (new.status = 'awaiting_confirmation') execute function refuse_park()`,
	} {
		if _, err := pool.Exec(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
}

// A park that fails on the database leaves the purchase reserved and the answer pending and retryable, and the
// reconciler expires it as payment_expired, which is retryable too: an unknown decline would never be.
func TestPay_B25_AFailedParkLeavesThePurchaseReservedForTheReconciler(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{confirmAbove: always()})
	refuseParks(t, r.pool)
	res := r.pay(a, s.url("/nft/1"), "park-fails")
	if res.Status != purchases.StatusPending || res.Reason != reasons.ProcessorUnavailable || !res.Retryable || res.PurchaseID == uuid.Nil {
		t.Fatalf("result = %+v", res)
	}
	if c := r.confirmRow(res.PurchaseID); c.Status != "reserved" || c.HasConfirmSet || c.HasSignedPayment || r.reservationOf(res.PurchaseID) != "reserved" {
		t.Fatalf("row %+v, reservation %s", c, r.reservationOf(res.PurchaseID))
	}
	r.clk.Advance(3 * time.Minute)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	final := r.pay(a, s.url("/nft/1"), "park-fails")
	if final.Status != "expired" || final.Reason != reasons.PaymentExpired || !final.Retryable {
		t.Fatalf("after the reconciler: %+v", final)
	}
	if r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 0 || r.chain.signCount() != 0 || s.signed.Load() != 0 {
		t.Fatalf("reservation %s, counter %d, %d signatures", r.reservationOf(res.PurchaseID), r.used(a), r.chain.signCount())
	}
}

// A seller that answers the re-read with a timeout or an error status is a seller in trouble, not one whose terms
// changed: the purchase ends with the reason the HTTP status table gives.
func TestResume_B25_SellerErrorStatusKeepsItsOwnReason(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   reasons.Reason
	}{
		{http.StatusInternalServerError, reasons.SellerError},
		{http.StatusServiceUnavailable, reasons.SellerError},
		{http.StatusTooManyRequests, reasons.SellerError},
		{http.StatusGatewayTimeout, reasons.ProcessorUnavailable},
		{http.StatusRequestTimeout, reasons.ProcessorUnavailable},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{confirmAbove: always()})
			res := r.parked(a, s.url("/nft/1"), "status-1")
			s.setProbeStatus(tc.status)
			if err := r.confirm(res.PurchaseID); err != nil {
				t.Fatal(err)
			}
			r.resume(res.PurchaseID)

			final := r.pay(a, s.url("/nft/1"), "status-1")
			if final.Status != "declined" || final.Reason != tc.want || !final.Retryable {
				t.Fatalf("result = %+v, want declined %s", final, tc.want)
			}
			if r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 0 || s.signed.Load() != 0 {
				t.Fatalf("reservation %s, counter %d", r.reservationOf(res.PurchaseID), r.used(a))
			}
		})
	}
}

// What a payment resumes from is sealed. State that cannot be opened (damaged, or another purchase's) ends the
// purchase with a reason and releases its reservation, instead of leaving it for the reconciler to expire.
func TestResume_B25_UnreadableStateDeclinesAndReleases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(r *rig, id, other uuid.UUID)
	}{
		{"damaged", func(r *rig, id, _ uuid.UUID) {
			if _, err := r.pool.Exec(context.Background(), "update purchases set confirm_state = '\\x0011' where id = $1", id); err != nil {
				r.t.Fatal(err)
			}
		}},
		{"another purchase's state", func(r *rig, id, other uuid.UUID) {
			if _, err := r.pool.Exec(context.Background(), "update purchases set confirm_state = (select confirm_state from purchases where id = $2) where id = $1", id, other); err != nil {
				r.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{confirmAbove: always(), daily: 100 * unit})
			res := r.parked(a, s.url("/nft/1"), "state-1")
			other := r.parked(a, s.url("/nft/2"), "state-2")
			tc.corrupt(r, res.PurchaseID, other.PurchaseID)
			if err := r.confirm(res.PurchaseID); err != nil {
				t.Fatal(err)
			}
			r.resume(res.PurchaseID)

			final := r.pay(a, s.url("/nft/1"), "state-1")
			if final.Status != "declined" || final.Reason != reasons.Unknown || final.Retryable {
				t.Fatalf("result = %+v", final)
			}
			if c := r.confirmRow(res.PurchaseID); c.Status != "declined" || c.HasSignedPayment || c.HasConfirmSet {
				t.Fatalf("row %+v", c)
			}
			if r.reservationOf(res.PurchaseID) != "released" || r.used(a) != 1_500_000 || s.signed.Load() != 0 || r.chain.signCount() != 0 {
				t.Fatalf("reservation %s, counter %d, %d signatures", r.reservationOf(res.PurchaseID), r.used(a), r.chain.signCount())
			}
			wantTypes(t, r, res.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
			if c := r.confirmRow(other.PurchaseID); c.Status != "awaiting_confirmation" {
				t.Fatalf("the other purchase: %+v", c)
			}
		})
	}
}

// Closing an agent and rejecting its waiting purchases one by one at the same moment neither deadlocks nor ends a
// purchase twice: each ends rejected, with one event and a released reservation.
func TestCloseAgentAndReject_B25_TwoWaitingPurchasesEndOnce(t *testing.T) {
	r := newRigOn(t, dbtest.NewLimited(t, 4))
	s := newSeller(t, r.anvil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for round := range 8 {
		a := r.agent(agentOpts{confirmAbove: always(), daily: 100 * unit})
		one := r.parked(a, s.url("/nft/1"), fmt.Sprintf("cr-%d-1", round))
		two := r.parked(a, s.url("/nft/2"), fmt.Sprintf("cr-%d-2", round))
		now := r.clk.Now()
		closeIt := func() error {
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			q := db.New(tx)
			if _, err := q.LockAgentForOwner(ctx, db.LockAgentForOwnerParams{ID: a.ID, OwnerID: r.owner}); err != nil {
				return err
			}
			if _, err := q.SetAgentStatus(ctx, db.SetAgentStatusParams{ID: a.ID, Status: "closed"}); err != nil {
				return err
			}
			if err := purchases.RejectWaitingIn(ctx, q, now, a.ID); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		calls := []func() error{
			closeIt,
			func() error { return r.rejectAt(one.PurchaseID, now) },
			func() error { return r.rejectAt(two.PurchaseID, now) },
		}
		errs := make([]error, len(calls))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Go(func() {
				<-start
				errs[i] = call()
			})
		}
		close(start)
		wg.Wait()
		if ctx.Err() != nil {
			t.Fatal("the calls did not finish within 60 seconds: a deadlock")
		}
		if errs[0] != nil {
			t.Fatalf("round %d: the close failed: %v", round, errs[0])
		}
		for _, err := range errs[1:] {
			if err != nil && !errors.Is(err, purchases.ErrNotWaiting) {
				t.Fatalf("round %d: a reject failed: %v", round, err)
			}
		}
		for _, id := range []uuid.UUID{one.PurchaseID, two.PurchaseID} {
			if c := r.confirmRow(id); c.Status != "declined" || c.Reason != string(reasons.ConfirmationRejected) || r.reservationOf(id) != "released" {
				t.Fatalf("round %d, purchase %s: %+v, reservation %s", round, id, c, r.reservationOf(id))
			}
			wantTypes(t, r, id, "purchase.awaiting_confirmation", "purchase.declined")
		}
		if r.used(a) != 0 {
			t.Fatalf("round %d: counter %d, want 0", round, r.used(a))
		}
	}
}

// P7 for a provider-held wallet (ADR 0102): with confirm always, the custody provider is not asked to sign until the
// owner has confirmed, and then the purchase is paid through it.
func TestP7_ProviderHeld_WithConfirmAlways_NotSignedBeforeConfirm(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{providerHeld: true, confirmAbove: always()})

	res := r.parked(a, s.url("/nft/1"), "provider-p7")
	if r.cdp.Signs() != 0 || r.chain.signCount() != 0 || s.signed.Load() != 0 {
		t.Fatalf("before the confirm: the provider signed %d times, the gateway asked %d times, the seller saw %d payments", r.cdp.Signs(), r.chain.signCount(), s.signed.Load())
	}
	if err := r.confirm(res.PurchaseID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	r.resume(res.PurchaseID)
	if p := r.purchase(a, "provider-p7"); p.Status != "approved" || r.cdp.Signs() != 1 || s.signed.Load() != 1 {
		t.Fatalf("after the confirm: purchase %s, %d provider signatures, %d payments; want approved, 1 and 1", p.Status, r.cdp.Signs(), s.signed.Load())
	}
}

// ADR 0099, P9: an owner-held wallet's purchase waits whatever the rules say, and the gateway never signs for it. A
// confirm without the owner's signature is refused and the purchase keeps waiting; one pushed past the confirm anyway
// has no signature to send, and the seller never sees a payment.
func TestPay_OwnerHeld_ParksAndNeverSigns(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{ownerHeld: true}) // the stored rules never ask

	res := r.parked(a, s.url("/nft/1"), "held-1")
	if r.chain.signCount() != 0 || s.signed.Load() != 0 {
		t.Fatalf("parking signed %d times, the seller saw %d payments", r.chain.signCount(), s.signed.Load())
	}
	if err := r.confirm(res.PurchaseID); !errors.Is(err, purchases.ErrSignatureRequired) {
		t.Fatalf("confirm: %v, want ErrSignatureRequired", err)
	}
	if c := r.confirmRow(res.PurchaseID); c.Status != "awaiting_confirmation" || c.ConfirmedAt != nil {
		t.Fatalf("after the refused confirm: %+v", c)
	}

	if _, err := db.New(r.pool).ConfirmPurchase(context.Background(), db.ConfirmPurchaseParams{ID: res.PurchaseID, Now: r.clk.Now()}); err != nil {
		t.Fatal(err)
	}
	r.resume(res.PurchaseID)
	if s.signed.Load() != 0 || r.onChain(a) != 10*unit {
		t.Fatalf("the seller saw %d payments, the wallet holds %d", s.signed.Load(), r.onChain(a))
	}
	if c := r.confirmRow(res.PurchaseID); c.Status != "declined" || c.HasSignedPayment || r.reservationOf(res.PurchaseID) != "released" {
		t.Fatalf("after a forced resume: %+v, reservation %s", c, r.reservationOf(res.PurchaseID))
	}
}
