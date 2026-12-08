//go:build integration

package budget_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/reasons"
)

// split is one agent's row of the Today read: what each rail spent on one UTC day, and the rule declines.
type split struct{ card, wallet, declined int64 }

func (r *rig) today(t *testing.T, agent uuid.UUID, day time.Time) split {
	t.Helper()
	rows, err := r.q.ListTodayForOwner(context.Background(), db.ListTodayForOwnerParams{OwnerID: r.owner, AgentID: &agent, Day: day})
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListTodayForOwner: %d rows, %v", len(rows), err)
	}
	return split{rows[0].CardMicro, rows[0].WalletMicro, rows[0].Declined}
}

// matchesCounter is the ADR 0058 equation: the two rails add up to the daily counter, whatever happened to the day.
func (r *rig) matchesCounter(t *testing.T, step string, agent uuid.UUID, want split) {
	t.Helper()
	got := r.today(t, agent, today())
	if got != want {
		t.Errorf("%s: today = %+v, want %+v", step, got, want)
	}
	if used := r.used(t, agent, today()); got.card+got.wallet != used {
		t.Errorf("%s: card %d + wallet %d = %d, but the daily counter is %d", step, got.card, got.wallet, got.card+got.wallet, used)
	}
}

// Both rails in one day, then every way a share leaves the counter: a release, a refund, and a wallet funds decline
// (which raises the counter and lowers it again with no reservation).
func TestToday_SplitEqualsDailyCounter(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	a := r.agent(t, agentOpts{})
	r.matchesCounter(t, "a new agent", a, split{})

	card := r.approved(t, req(a, "card", 35*unit))
	wallet := r.approved(t, req(a, "wallet", 1_500_000))
	r.matchesCounter(t, "both reserved", a, split{card: 35 * unit, wallet: 1_500_000})

	if _, err := r.svc.Commit(ctx, card.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Commit(ctx, wallet.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	r.matchesCounter(t, "both committed", a, split{card: 35 * unit, wallet: 1_500_000})

	open := r.approved(t, req(a, "card", 5*unit))
	r.matchesCounter(t, "a third reserved", a, split{card: 40 * unit, wallet: 1_500_000})
	if _, err := r.svc.Release(ctx, open.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	r.matchesCounter(t, "the third released", a, split{card: 35 * unit, wallet: 1_500_000})

	r.bal.set(func(f *fakeBalance) { f.balance = 0 })
	r.declined(t, req(a, "wallet", unit), reasons.InsufficientFunds, budget.RuleFunds)
	r.matchesCounter(t, "a funds decline", a, split{card: 35 * unit, wallet: 1_500_000, declined: 1})

	if _, err := budget.RefundIn(ctx, r.q, card.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	r.matchesCounter(t, "the card purchase refunded", a, split{wallet: 1_500_000, declined: 1})

	if _, err := budget.RefundIn(ctx, r.q, wallet.Purchase.ID); err != nil {
		t.Fatal(err)
	}
	r.matchesCounter(t, "the wallet purchase refunded", a, split{declined: 1})
}

// The day is the clock's UTC day: 23:59:59 and 00:00:00 fall on different days, for the rails and for the declines.
func TestToday_UTCBoundary(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{per: 10 * unit, daily: 1000 * unit})
	day1, day2 := today(), today().AddDate(0, 0, 1)
	r.clk = clock.NewFake(day1.Add(24*time.Hour - time.Second))
	r.svc = budget.NewService(r.pool, r.clk, r.bal)

	r.approved(t, req(a, "card", 3*unit))
	r.declined(t, req(a, "card", 11*unit), reasons.LimitExceeded, budget.RulePerPurchaseCap)
	r.clk.Advance(time.Second) // 00:00:00 UTC the next day
	r.approved(t, req(a, "wallet", 2*unit))
	r.declined(t, req(a, "card", 12*unit), reasons.LimitExceeded, budget.RulePerPurchaseCap)
	r.declined(t, req(a, "card", 13*unit), reasons.LimitExceeded, budget.RulePerPurchaseCap)

	if got, want := r.today(t, a, day1), (split{card: 3 * unit, declined: 1}); got != want {
		t.Errorf("day 1 = %+v, want %+v", got, want)
	}
	if got, want := r.today(t, a, day2), (split{wallet: 2 * unit, declined: 2}); got != want {
		t.Errorf("day 2 = %+v, want %+v", got, want)
	}
	for _, day := range []time.Time{day1, day2} {
		if got := r.today(t, a, day); got.card+got.wallet != r.used(t, a, day) {
			t.Errorf("%s: split %d, counter %d", day.Format(time.DateOnly), got.card+got.wallet, r.used(t, a, day))
		}
	}
}

// Only the gateway's own refusals count. A purchase the issuer or seller declined after it was reserved carries the
// same reasons (a card code 61 is limit_exceeded), so the count cannot go by reason: it goes by there being no
// reservation, since a rule decline never makes one.
func TestToday_DeclinedCountsRuleDeclinesOnly(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	ctx := context.Background()
	a := r.agent(t, agentOpts{per: 10 * unit, daily: 1000 * unit})
	other := r.agent(t, agentOpts{per: 10 * unit, daily: 1000 * unit})

	r.declined(t, req(a, "card", 11*unit), reasons.LimitExceeded, budget.RulePerPurchaseCap)
	notListed := req(a, "wallet", unit)
	notListed.SellerHost = "other.example"
	r.declined(t, notListed, reasons.SellerNotAllowed, budget.RuleAllowedSellers)
	r.declined(t, req(other, "card", 11*unit), reasons.LimitExceeded, budget.RulePerPurchaseCap)
	if got := r.today(t, a, today()).declined; got != 2 {
		t.Fatalf("declined = %d after two rule declines, want 2 (the other agent's decline is not this one's)", got)
	}

	// An issuer decline: reserved, paid, declined with a colliding reason, reservation released.
	for _, reason := range []reasons.Reason{reasons.LimitExceeded, reasons.InsufficientFunds, reasons.Unknown} {
		out := r.approved(t, req(a, "card", unit))
		if _, err := r.pool.Exec(ctx, `update purchases set status = 'declined', reason = $2,
			raw = raw || '{"decline":{"rule":"card_code"}}' where id = $1`, out.Purchase.ID, string(reason)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.svc.Release(ctx, out.Purchase.ID); err != nil {
			t.Fatal(err)
		}
	}
	r.matchesCounter(t, "three issuer declines", a, split{declined: 2})
}

// Twenty payments at once on both rails against a limit that fits twelve, then the twelve settle at once too: some
// commit, some release. The two rails still add up to the counter, and each of the eight refusals is counted once.
func TestToday_ConcurrentPurchases_TotalMatchesCounter(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	a := r.agent(t, agentOpts{per: 5 * unit, daily: 12 * unit})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	outs := make([]budget.Outcome, 20)
	together := func(each func(i int) error) {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range outs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := each(i); err != nil {
					t.Errorf("payment %d: %v", i, err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
	together(func(i int) (err error) {
		source := "card"
		if i%2 == 1 {
			source = "wallet"
		}
		outs[i], err = r.svc.Reserve(ctx, req(a, source, unit))
		return err
	})
	if got := r.today(t, a, today()); got.card+got.wallet != 12*unit || got.declined != 8 {
		t.Fatalf("after reserving: %+v, want 12 units spent and 8 declined", got)
	}
	together(func(i int) (err error) {
		switch {
		case outs[i].Decline != nil:
		case i%3 == 0:
			_, err = r.svc.Release(ctx, outs[i].Purchase.ID)
		default:
			_, err = r.svc.Commit(ctx, outs[i].Purchase.ID)
		}
		return err
	})

	got := r.today(t, a, today())
	if got.declined != 8 {
		t.Errorf("declined = %d, want 8", got.declined)
	}
	if used := r.used(t, a, today()); got.card+got.wallet != used || used == 0 || used == 12*unit {
		t.Errorf("card %d + wallet %d, counter %d: want them equal, below 12 units (some released) and above 0", got.card, got.wallet, used)
	}
}
