//go:build integration

package budget_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"pgregory.net/rapid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
)

// follow says what happens to a reservation after it is made.
type follow int

const (
	leave follow = iota
	commit
	release
	commitThenRelease
	releaseThenCommit
)

type op struct {
	amount int64
	wallet bool
	follow follow
}

func drawOps(t *rapid.T, walletOnly bool, maxAmount int) []op {
	one := rapid.Custom(func(t *rapid.T) op {
		return op{
			amount: int64(rapid.IntRange(1, maxAmount).Draw(t, "amount")),
			wallet: walletOnly || rapid.Bool().Draw(t, "wallet"),
			follow: follow(rapid.IntRange(0, 4).Draw(t, "follow")),
		}
	})
	return rapid.SliceOfN(one, 1, 30).Draw(t, "ops")
}

// exercise runs the ops from 8 goroutines against one fresh agent, then checks the books from the database.
// rapid's T is not goroutine-safe, so everything is drawn first and goroutines report errors through a slice.
func exercise(t *rapid.T, r *rig, per, daily, balance int64, ops []op) {
	a := r.agent(t, agentOpts{per: per, daily: daily})
	r.bal.set(func(f *fakeBalance) { f.balance = balance; f.err = nil; f.delay = time.Millisecond })
	ctx := context.Background()

	var (
		next     atomic.Int64
		mu       sync.Mutex
		failures []error
		wg       sync.WaitGroup
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		failures = append(failures, err)
	}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(ops) {
					return
				}
				if err := runOp(ctx, r, a, ops[i]); err != nil {
					fail(fmt.Errorf("op %d %+v: %w", i, ops[i], err))
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range failures {
		t.Error(err)
	}

	rows, err := r.pool.Query(ctx, `select source, amount_micro, status from reservations where agent_id = $1`, a)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var live, openWallet int64
	for rows.Next() {
		var source, status string
		var amount int64
		if err := rows.Scan(&source, &amount, &status); err != nil {
			t.Fatal(err)
		}
		if amount > per {
			t.Errorf("a reservation of %d passed the per-purchase cap %d", amount, per)
		}
		if status != "released" {
			live += amount
		}
		if status == "reserved" && source == "wallet" {
			openWallet += amount
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var used int64
	err = r.pool.QueryRow(ctx, `select coalesce(sum(used_micro), 0)::bigint from limit_usage where agent_id = $1`, a).Scan(&used)
	if err != nil {
		t.Fatal(err)
	}
	if used != live {
		t.Errorf("counter %d differs from the committed plus reserved total %d", used, live)
	}
	if used > daily {
		t.Errorf("counter %d passed the daily limit %d", used, daily)
	}
	var left int64
	r.bal.set(func(f *fakeBalance) { left = f.balance })
	if openWallet > left {
		t.Errorf("open wallet reservations %d pass the balance %d", openWallet, left)
	}
}

func runOp(ctx context.Context, r *rig, a uuid.UUID, o op) error {
	source := "card"
	if o.wallet {
		source = "wallet"
	}
	out, err := r.svc.Reserve(ctx, req(a, source, o.amount))
	if err != nil || out.Reservation == nil {
		return err
	}
	id := out.Purchase.ID
	steps := map[follow][]string{
		commit: {"commit"}, release: {"release"}, commitThenRelease: {"commit", "release"}, releaseThenCommit: {"release", "commit"},
	}[o.follow]
	for _, step := range steps {
		switch step {
		case "commit":
			// Money moves, then the reservation commits; a commit after a release changes nothing and moves no money.
			if o.wallet && o.follow != releaseThenCommit {
				r.bal.set(func(f *fakeBalance) { f.balance -= o.amount })
			}
			_, err = r.svc.Commit(ctx, id)
		case "release":
			_, err = r.svc.Release(ctx, id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func TestP1_DailyAndCapNeverPassedUnderConcurrency(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	rapid.Check(t, func(t *rapid.T) {
		per := int64(rapid.IntRange(1, 500).Draw(t, "per"))
		daily := int64(rapid.IntRange(1, 2000).Draw(t, "daily"))
		exercise(t, r, per, daily, 1_000_000, drawOps(t, false, 600))
	})
}

func TestP2_OpenWalletReservationsNeverPassBalance(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	rapid.Check(t, func(t *rapid.T) {
		balance := int64(rapid.IntRange(0, 3000).Draw(t, "balance"))
		exercise(t, r, 1000, 1_000_000, balance, drawOps(t, true, 700))
	})
}

// stepOn is one thing that can happen to a purchase, as the database sees it: the pay flow parks it and moves it to
// paying, the owner confirms or rejects it, and the reconciler expires one that is still reserved.
type stepOn int

const (
	park stepOn = iota
	confirmIt
	rejectIt
	expireIt
	payIt
)

// runStep reports whether the pay step moved the purchase to paying.
func runStep(ctx context.Context, r *rig, id uuid.UUID, s stepOn) (paid bool, err error) {
	switch s {
	case park:
		_, err = r.q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: id, ConfirmBy: t0.Add(time.Hour), ConfirmState: []byte("state"), Now: t0})
	case confirmIt:
		_, err = r.q.ConfirmPurchase(ctx, db.ConfirmPurchaseParams{ID: id, Now: t0})
	case rejectIt, expireIt:
		from, to := "awaiting_confirmation", "declined"
		if s == expireIt {
			from, to = "reserved", "expired"
		}
		err = r.finish(ctx, id, from, to)
	case payIt:
		var n int64
		n, err = r.q.MarkPurchasePaying(ctx, db.MarkPurchasePayingParams{ID: id, SignedPayment: []byte("sealed"), Raw: []byte("{}"), UpdatedAt: t0})
		paid = n == 1
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil // another step won
	}
	return paid, err
}

// finish moves a purchase and releases its reservation in one transaction, as the real settlers do.
func (r *rig) finish(ctx context.Context, id uuid.UUID, from, to string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	if _, err := q.FinishPurchase(ctx, db.FinishPurchaseParams{ID: id, OldStatus: from, NewStatus: to, Raw: []byte("{}"), UpdatedAt: t0}); err != nil {
		return err
	}
	if _, err := budget.ReleaseIn(ctx, q, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// P7: a purchase that needs a confirmation is never signed or paid without one, however park, confirm, reject, expiry
// and the pay step interleave. The invariant is read from the database; the counters show the run was not vacuous.
func TestP7_NeverPaidWithoutConfirmation(t *testing.T) {
	r := newRig(t, dbtest.NewLimited(t, 4))
	var paidConfirmed, paidFree atomic.Int64
	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		needs := r.agent(t, agentOpts{confirmAbove: micros(0)})
		free := r.agent(t, agentOpts{})
		var ids []uuid.UUID
		for i := range rapid.IntRange(3, 8).Draw(t, "purchases") {
			agent := needs
			if i%3 == 2 {
				agent = free
			}
			out, err := r.svc.Reserve(ctx, req(agent, "wallet", 1))
			if err != nil || out.Reservation == nil {
				t.Fatalf("Reserve: %v", err)
			}
			if out.Confirm != (agent == needs) {
				t.Fatalf("Confirm = %v for agent needs=%v", out.Confirm, agent == needs)
			}
			ids = append(ids, out.Purchase.ID)
		}
		// P8: a purchase that needs no confirmation, reserved for an agent that was then frozen, closed or expired, joins
		// the random steps last and is never moved to paying.
		stopped := r.agent(t, agentOpts{})
		held, heldErr := r.svc.Reserve(ctx, req(stopped, "wallet", 1))
		if heldErr != nil || held.Reservation == nil {
			t.Fatalf("Reserve: %v", heldErr)
		}
		stop := rapid.SampledFrom([]string{
			"update agents set status = 'frozen' where id = $1",
			"update agents set status = 'closed' where id = $1",
			"update agents set expires_at = '2000-01-01T00:00:00Z' where id = $1",
		}).Draw(t, "stop")
		if _, err := r.pool.Exec(ctx, stop, stopped); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, held.Purchase.ID)
		// Every run first takes one purchase that needs a confirmation through park, confirm and pay, and one that does
		// not through pay, so the counters below are never zero by luck of the draw. The random steps follow.
		// ids[1] needs a confirmation too and is never confirmed here: the pay step must refuse it before and after its park.
		for _, s := range []struct {
			id      uuid.UUID
			step    stepOn
			refused bool
		}{
			{ids[0], park, false}, {ids[0], confirmIt, false}, {ids[0], payIt, false}, {ids[2], payIt, false},
			{ids[1], payIt, true}, {ids[1], park, false}, {ids[1], payIt, true},
			{held.Purchase.ID, payIt, true},
		} {
			paid, err := runStep(ctx, r, s.id, s.step)
			if err != nil || (s.step == payIt && paid == s.refused) {
				t.Fatalf("step %d of the guaranteed path on purchase %s: paid %v (want refused %v), %v", s.step, s.id, paid, s.refused, err)
			}
		}
		type op struct {
			id   uuid.UUID
			step stepOn
		}
		steps := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) op {
			return op{ids[rapid.IntRange(0, len(ids)-1).Draw(t, "purchase")], stepOn(rapid.IntRange(0, 4).Draw(t, "step"))}
		}), 1, 40).Draw(t, "steps")

		var (
			next atomic.Int64
			mu   sync.Mutex
			errs []error
			wg   sync.WaitGroup
		)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					i := int(next.Add(1)) - 1
					if i >= len(steps) {
						return
					}
					if _, err := runStep(ctx, r, steps[i].id, steps[i].step); err != nil {
						mu.Lock()
						errs = append(errs, err)
						mu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		for _, err := range errs {
			t.Error(err)
		}

		var bad int
		err := r.pool.QueryRow(ctx, "select count(*) from purchases where needs_confirmation and confirmed_at is null and (status = 'paying' or signed_payment is not null) and agent_id = $1", needs).Scan(&bad)
		if err != nil || bad != 0 {
			t.Fatalf("%d purchases that needed a confirmation were moved to paying without one (%v)", bad, err)
		}
		err = r.pool.QueryRow(ctx, "select count(*) from purchases where agent_id = $1 and (status = 'paying' or signed_payment is not null)", stopped).Scan(&bad)
		if err != nil || bad != 0 {
			t.Fatalf("%d purchases of a stopped agent were moved to paying (P8) (%v)", bad, err)
		}
		var confirmed, unflagged int64
		err = r.pool.QueryRow(ctx, "select count(*) from purchases where status = 'paying' and agent_id = $1", needs).Scan(&confirmed)
		if err == nil {
			err = r.pool.QueryRow(ctx, "select count(*) from purchases where status = 'paying' and agent_id = $1", free).Scan(&unflagged)
		}
		if err != nil {
			t.Fatal(err)
		}
		paidConfirmed.Add(confirmed)
		paidFree.Add(unflagged)
	})
	if paidConfirmed.Load() == 0 || paidFree.Load() == 0 {
		t.Errorf("the run never moved a confirmed purchase (%d) and an unflagged one (%d) to paying, so it proved nothing", paidConfirmed.Load(), paidFree.Load())
	}
}
