//go:build integration

package purchases_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
)

// P8: a frozen, closed or expired agent never starts a payment. The flow checks the agent before it signs, sends the
// owner's profile or asks for a card token, and the statement that moves a purchase to paying checks it again.

// stops are the three ways an owner, or time, stops an agent, with the reason its purchase is declined for: the one a
// new purchase gets, and agent_frozen for a closed agent, which can make no new purchase at all.
var stops = []struct {
	name, stmt string
	reason     reasons.Reason
}{
	{"frozen", "update agents set status = 'frozen' where id = $1", reasons.AgentFrozen},
	{"closed", "update agents set status = 'closed' where id = $1", reasons.AgentFrozen},
	{"expired", "update agents set expires_at = '2000-01-01T00:00:00Z' where id = $1", reasons.AgentExpired},
}

// stopAgent runs a stop statement. It reports a failure with Errorf, because the hooks that call it run off the test's goroutine.
func (r *rig) stopAgent(a db.Agent, stmt string) {
	if _, err := r.pool.Exec(context.Background(), stmt, a.ID); err != nil {
		r.t.Errorf("stopping the agent: %v", err)
	}
}

// stopOnReserve makes the reservation of the agent's next purchase stop the agent in the same transaction, so the stop
// lands after Reserve checked the agent and before the flow goes on.
func stopOnReserve(t *testing.T, r *rig, stmt string) {
	t.Helper()
	body := "begin " + strings.ReplaceAll(stmt, "$1", "new.agent_id") + "; return new; end"
	for _, s := range []string{
		`create function stop_agent() returns trigger language plpgsql as $f$` + body + `$f$`,
		`create trigger stop_agent after insert on purchases for each row execute function stop_agent()`,
	} {
		if _, err := r.pool.Exec(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
}

// wantStopped expects the purchase declined for reason with its reservation released and the given events, no signature
// stored, and the seller never sent a payment.
func wantStopped(t *testing.T, r *rig, s *testSeller, a db.Agent, requestID string, reason reasons.Reason, events ...string) {
	t.Helper()
	p := r.purchase(a, requestID)
	if p.Status != "declined" || p.Reason != string(reason) || p.ReservationStatus != "released" || p.Signed != nil || r.used(a) != 0 {
		t.Fatalf("purchase %+v, counter %d, want declined %s", p, r.used(a), reason)
	}
	if d := purchases.DeclineOf([]byte(p.Raw)); d == nil || d.Reason != reason {
		t.Errorf("decline %+v, want %s", d, reason)
	}
	if s.signed.Load() != 0 || len(s.sawSignatures()) != 0 {
		t.Fatalf("the seller received %d payments", s.signed.Load())
	}
	wantTypes(t, r, p.ID, events...)
	if res := r.pay(a, s.url("/nft/1"), requestID); res.Status != "declined" || res.Reason != reason || res.Retryable {
		t.Errorf("the agent's replay: %+v", res)
	}
}

func TestP8_FrozenAgentNeverStartsAPayment(t *testing.T) {
	for _, stop := range stops {
		// Between the owner's confirm and the background payment: twenty starts at once read the agent before the seller
		// is asked again, so nothing is signed or sent, and the purchase ends once.
		t.Run(stop.name+" after the confirm", func(t *testing.T) {
			r := newRigOn(t, dbtest.NewLimited(t, 4))
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{confirmAbove: always()})
			res := r.parked(a, s.url("/nft/1"), "p8-confirm")
			if err := r.confirm(res.PurchaseID); err != nil {
				t.Fatal(err)
			}
			r.stopAgent(a, stop.stmt)
			probes := s.probes.Load()
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
					defer cancel()
					if err := r.svc.Resume(ctx, res.PurchaseID); err != nil {
						t.Errorf("Resume: %v", err)
					}
				})
			}
			wg.Wait()
			if s.probes.Load() != probes || r.chain.signCount() != 0 {
				t.Fatalf("the seller was asked again (%d probes, was %d) or a payment was signed (%d)", s.probes.Load(), probes, r.chain.signCount())
			}
			wantStopped(t, r, s, a, "p8-confirm", stop.reason, "purchase.awaiting_confirmation", "purchase.declined")
		})

		// Between the reservation and the payment, with no confirmation: nothing is signed.
		t.Run(stop.name+" after the reservation", func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{})
			stopOnReserve(t, r, stop.stmt)
			if res := r.pay(a, s.url("/nft/1"), "p8-reserve"); res.Status != "declined" || res.Reason != stop.reason || res.Retryable {
				t.Fatalf("result = %+v", res)
			}
			if r.chain.signCount() != 0 {
				t.Fatalf("%d payments were signed", r.chain.signCount())
			}
			wantStopped(t, r, s, a, "p8-reserve", stop.reason, "purchase.declined")
		})

		// After the flow's own check, while it signs: the statement that moves the purchase to paying refuses it, so the
		// signature is never stored or sent, and the purchase is declined at once rather than left to expire.
		t.Run(stop.name+" while signing", func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{})
			r.chain.set(func(f *faultChain) { f.beforeSign = func(context.Context) { r.stopAgent(a, stop.stmt) } })
			if res := r.pay(a, s.url("/nft/1"), "p8-sign"); res.Status != "declined" || res.Reason != stop.reason || res.Retryable {
				t.Fatalf("result = %+v", res)
			}
			wantStopped(t, r, s, a, "p8-sign", stop.reason, "purchase.declined")
		})
	}
}

// A payment already sent is not stopped by a later freeze: the reconciler settles it as before.
func TestP8_AlreadyPayingIsNotStopped(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	crashAfterPaying(t, r, s, a, "p8-paying")
	r.stopAgent(a, stops[0].stmt)

	s.settleHeld()
	r.clk.Advance(71 * time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.purchase(a, "p8-paying")
	if p.Status != "paid_no_delivery" || p.ReservationStatus != "committed" || r.used(a) != 1_500_000 || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("purchase %+v, counter %d, wallet %d", p, r.used(a), r.onChain(a))
	}
	if s.signed.Load() != 1 {
		t.Fatalf("the seller saw %d payments, want the one sent before the freeze", s.signed.Load())
	}
}

// On the card rail the owner's profile is personal data and the card token moves money: neither reaches the shop or
// the payment provider for a stopped agent, whether it stopped while the purchase waited for the owner or right after
// the reservation. A stop after the token is refused by the statement, so complete is never sent.
func TestCheckout_P8_FrozenAfterConfirm_NoProfileNoToken(t *testing.T) {
	for _, stop := range stops {
		t.Run(stop.name+" after the confirm", func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{confirmAbove: always()})
			session := c.shop.newSession(sessionCents)
			first := c.parkedCheckout(a, session)
			if err := c.confirm(first.PurchaseID); err != nil {
				t.Fatal(err)
			}
			c.stopAgent(a, stop.stmt)
			c.resume(first.PurchaseID)
			wantEndedBeforeTheShop(t, c, a, session, stop.reason)
			if c.shop.reads() != 1 {
				t.Errorf("the shop was read %d times, want only the first call's", c.shop.reads())
			}
		})
		t.Run(stop.name+" after the reservation", func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{})
			session := c.shop.newSession(sessionCents)
			stopOnReserve(t, c.rig, stop.stmt)
			wantDeclined(t, c.checkout(a, session), stop.reason, false)
			p := c.attempt(a, session, 1)
			if p.Status != "declined" || p.ReservationStatus != "released" || c.used(a) != 0 {
				t.Fatalf("purchase %+v, counter %d", p, c.used(a))
			}
			wantCounts(t, c.shop, 0, 0, 0)
			if c.shop.updates() != 0 || c.cards.n.Load() != 0 {
				t.Errorf("the shop got %d profile updates; the card was opened %d times", c.shop.updates(), c.cards.n.Load())
			}
			wantTypes(t, c.rig, p.ID, "purchase.declined")
		})
		t.Run(stop.name+" after the token", func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{})
			session := c.shop.newSession(sessionCents)
			c.shop.set(func(s *testShop) { s.onToken = func(*http.Request) { c.stopAgent(a, stop.stmt) } })
			wantDeclined(t, c.checkout(a, session), stop.reason, false)
			p := c.attempt(a, session, 1)
			if p.Status != "declined" || p.ReservationStatus != "released" || p.Signed != nil || c.used(a) != 0 {
				t.Fatalf("purchase %+v, counter %d", p, c.used(a))
			}
			wantCounts(t, c.shop, 1, 0, 0)
			wantTypes(t, c.rig, p.ID, "purchase.declined")
		})
	}
}
