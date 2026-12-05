//go:build integration

package budget_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"pgregory.net/rapid"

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
