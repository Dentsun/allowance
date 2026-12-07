//go:build integration

package purchases_test

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
)

func (c *checkoutRig) checkRefunds(rec *purchases.Reconciler) {
	c.t.Helper()
	if err := rec.CheckRefunds(context.Background()); err != nil {
		c.t.Fatal(err)
	}
}

// usedOn is the agent's daily counter for the UTC day of t.
func (c *checkoutRig) usedOn(a db.Agent, t time.Time) int64 {
	c.t.Helper()
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	var n int64
	if err := c.pool.QueryRow(context.Background(), "select coalesce(sum(used_micro), 0)::bigint from limit_usage where agent_id = $1 and usage_date = $2", a.ID, day).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

// purchaseByID reads a purchase with its reservation status.
func (c *checkoutRig) purchaseByID(id uuid.UUID) row {
	c.t.Helper()
	var p row
	err := c.pool.QueryRow(context.Background(),
		`select p.id, p.status, p.reason, p.payment_ref, p.raw::text, p.signed_payment, p.amount_micro, r.status
		 from purchases p join reservations r on r.purchase_id = p.id where p.id = $1`, id).Scan(&p.ID, &p.Status, &p.Reason, &p.Ref, &p.Raw, &p.Signed, &p.AmountMicro, &p.ReservationStatus)
	if err != nil {
		c.t.Fatal(err)
	}
	return p
}

// approved pays a new session and returns the purchase, which must be approved with an order.
func (c *checkoutRig) approved(a db.Agent) (session string, p row) {
	c.t.Helper()
	session = c.shop.newSession(sessionCents)
	if res := c.checkout(a, session); res.Status != "approved" || res.OrderID == "" {
		c.t.Fatalf("result = %+v", res)
	}
	return session, c.attempt(a, session, 1)
}

// B19: the shop refunds an approved card purchase. One pass marks it refunded and releases its reservation and its
// share of the daily counter; a second pass changes nothing and does not read the order again.
func TestRefund_MarksRefundedOnce(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	s1, first := c.approved(a)
	_, second := c.approved(a)
	if got := c.used(a); got != 2*sessionMicros {
		t.Fatalf("counter %d before the refund, want %d", got, 2*sessionMicros)
	}
	order1 := c.orderOf(first.ID)
	c.shop.refundOrder(order1)

	rec := purchases.NewReconciler(c.co)
	c.checkRefunds(rec)
	c.checkRefunds(rec)

	p := c.attempt(a, s1, 1)
	if p.Status != "refunded" || p.ReservationStatus != "released" || p.Ref != first.Ref || c.orderOf(p.ID) != order1 {
		t.Fatalf("purchase = %+v order %q, want refunded, released, with its payment ref %q and order %q kept", p, c.orderOf(p.ID), first.Ref, order1)
	}
	if p := c.purchaseByID(second.ID); p.Status != "approved" || p.ReservationStatus != "committed" {
		t.Fatalf("the unrefunded purchase = %+v", p)
	}
	if got := c.used(a); got != sessionMicros {
		t.Errorf("counter %d after two passes, want %d: one release", got, sessionMicros)
	}
	if got, want := c.shop.orderReadIDs(), []string{"ord_1", "ord_2", "ord_2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("orders read %v, want %v: a refunded purchase is not read again", got, want)
	}
	// The same session replays the refund, not a decline and not a new payment.
	res := c.checkout(a, s1)
	if res.Status != "refunded" || res.OrderID != order1 || res.PurchaseID != first.ID || res.PaymentRef != first.Ref || res.Reason != "" || res.Message == "" {
		t.Errorf("replay = %+v", res)
	}
	if n := c.purchaseCount(a); n != 2 {
		t.Errorf("%d purchases, want 2", n)
	}
	wantCounts(t, c.shop, 2, 2, 2)
}

// The counter that drops is the one of the day the purchase was reserved on, not today's.
func TestRefund_ReleasesCounterOfItsDayOnce(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	day1 := c.clk.Now()
	_, first := c.approved(a)
	c.clk.Advance(48 * time.Hour)
	day3 := c.clk.Now()
	c.approved(a)
	if c.usedOn(a, day1) != sessionMicros || c.usedOn(a, day3) != sessionMicros {
		t.Fatalf("counters %d and %d before the refund, want %d each", c.usedOn(a, day1), c.usedOn(a, day3), sessionMicros)
	}
	c.shop.refundOrder(c.orderOf(first.ID))

	rec := purchases.NewReconciler(c.co)
	c.checkRefunds(rec)
	c.checkRefunds(rec)

	if got := c.usedOn(a, day1); got != 0 {
		t.Errorf("the first day's counter is %d, want 0", got)
	}
	if got := c.usedOn(a, day3); got != sessionMicros {
		t.Errorf("today's counter is %d, want %d untouched", got, sessionMicros)
	}
}

// Only a card purchase with an order, approved within 7 days, is read at the shop.
func TestRefund_OnlyCardApprovedLast7Days(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	// A wallet purchase first: the clock moves on afterwards, and a signed payment must meet the chain's own time.
	seller := newSeller(t, c.anvil)
	if res := c.pay(a, seller.url("/nft/1"), "wallet-1"); res.Status != "approved" {
		t.Fatalf("wallet purchase = %+v", res)
	}
	_, old := c.approved(a)
	c.clk.Advance(6 * 24 * time.Hour)
	sNew, recent := c.approved(a)
	_, declined := c.declinedOnLaterSession(a)
	c.clk.Advance(2 * 24 * time.Hour)
	for _, id := range []string{c.orderOf(old.ID), c.orderOf(recent.ID)} {
		c.shop.refundOrder(id)
	}

	c.checkRefunds(purchases.NewReconciler(c.co))

	if got, want := c.shop.orderReadIDs(), []string{c.orderOf(recent.ID)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("orders read %v, want only %v", got, want)
	}
	for _, k := range []struct {
		what string
		id   uuid.UUID
		want string
	}{
		{"the 8-day-old card purchase", old.ID, "approved"},
		{"the wallet purchase", c.purchase(a, "wallet-1").ID, "approved"},
		{"the declined card purchase", declined.ID, "declined"},
	} {
		if got := c.purchaseByID(k.id).Status; got != k.want {
			t.Errorf("%s is %s, want %s", k.what, got, k.want)
		}
	}
	if p := c.attempt(a, sNew, 1); p.Status != "refunded" {
		t.Errorf("the recent card purchase is %s, want refunded", p.Status)
	}
}

// declinedOnLaterSession pays a session that the issuer declines, for a purchase that is not approved.
func (c *checkoutRig) declinedOnLaterSession(a db.Agent) (string, row) {
	c.t.Helper()
	c.shop.set(func(s *testShop) { s.code = "51" })
	defer c.shop.set(func(s *testShop) { s.code = "" })
	session := c.shop.newSession(sessionCents)
	if res := c.checkout(a, session); res.Status != "declined" {
		c.t.Fatalf("result = %+v", res)
	}
	return session, c.attempt(a, session, 1)
}

// A shop that does not answer changes nothing; the next pass finds the refund.
func TestRefund_ShopDown_RetriesNextHour(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	_, p := c.approved(a)
	c.shop.set(func(s *testShop) { s.ordersDown = true })
	c.shop.refundOrder(c.orderOf(p.ID))
	rec := purchases.NewReconciler(c.co)

	c.checkRefunds(rec)
	if got := c.purchaseByID(p.ID); got.Status != "approved" || got.ReservationStatus != "committed" || c.used(a) != sessionMicros {
		t.Fatalf("after a failed pass: %+v, counter %d", got, c.used(a))
	}

	c.clk.Advance(time.Hour)
	c.shop.set(func(s *testShop) { s.ordersDown = false })
	c.checkRefunds(rec)
	if got := c.purchaseByID(p.ID); got.Status != "refunded" || got.ReservationStatus != "released" || c.used(a) != 0 {
		t.Fatalf("after the next pass: %+v, counter %d", got, c.used(a))
	}
}

// A 200 that names another order, or is not JSON, is ignored even when it says refunded.
func TestRefund_IgnoresReplyThatIsNotThisOrders(t *testing.T) {
	for _, reply := range []string{"other_order", "not_json"} {
		t.Run(reply, func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{})
			_, p := c.approved(a)
			c.shop.set(func(s *testShop) { s.orderReply = reply })

			c.checkRefunds(purchases.NewReconciler(c.co))

			if got := c.purchaseByID(p.ID); got.Status != "approved" || got.ReservationStatus != "committed" || c.used(a) != sessionMicros {
				t.Fatalf("after the reply: %+v, counter %d", got, c.used(a))
			}
		})
	}
}

// RunRefunds makes the passes itself, on its interval, until its context ends.
func TestRefund_RunChecksOnItsInterval(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	_, p := c.approved(a)
	c.shop.refundOrder(c.orderOf(p.ID))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { purchases.NewReconciler(c.co).RunRefunds(ctx, 20*time.Millisecond); close(done) }()
	c.waitFor("the refund pass", func() bool { return c.purchaseByID(p.ID).Status == "refunded" })
	cancel()
	<-done
}

// Twenty passes at once, as when several gateways run, move the purchase once and lower the counter once.
func TestRefund_Concurrent(t *testing.T) {
	c := newCheckoutRigOn(t, dbtest.NewLimited(t, 2))
	a := c.cardAgent(agentOpts{})
	_, first := c.approved(a)
	c.approved(a)
	c.shop.refundOrder(c.orderOf(first.ID))
	rec := purchases.NewReconciler(c.co)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	errs := make([]error, 20)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			<-start
			errs[i] = rec.CheckRefunds(ctx)
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
	if p := c.purchaseByID(first.ID); p.Status != "refunded" || p.ReservationStatus != "released" {
		t.Fatalf("purchase = %+v", p)
	}
	if got := c.used(a); got != sessionMicros {
		t.Errorf("counter %d, want %d: one release however many passes", got, sessionMicros)
	}
}
