//go:build integration

package purchases_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
)

// B26: every purchase change writes one event and one activity row, in the transaction of the change itself.

func eventTypes(t *testing.T, pool *pgxpool.Pool, purchase uuid.UUID) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `select type from events where purchase_id = $1 order by id`, purchase)
	if err != nil {
		t.Fatal(err)
	}
	types, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return types
}

func purchaseActivityRows(t *testing.T, pool *pgxpool.Pool, purchase uuid.UUID) int {
	t.Helper()
	return dbtest.Count(t, pool, `select count(*) from activity where kind = 'purchase' and input->>'purchase_id' = $1::text`, purchase)
}

func TestEvents_B26_EveryEndingWritesOneEvent(t *testing.T) {
	type ending struct {
		name string
		// atCreation: the purchase is written already ended, so its event is stamped with its creation, not a later change.
		atCreation bool
		run        func(t *testing.T) (pool *pgxpool.Pool, owner, agent, purchase uuid.UUID, wantTypes []string)
		check      func(t *testing.T, payload map[string]any)
	}
	walletCase := func(setup func(r *rig) agentOpts, act func(r *rig, s *testSeller, a db.Agent) string, want ...string) func(t *testing.T) (*pgxpool.Pool, uuid.UUID, uuid.UUID, uuid.UUID, []string) {
		return func(t *testing.T) (*pgxpool.Pool, uuid.UUID, uuid.UUID, uuid.UUID, []string) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(setup(r))
			key := act(r, s, a)
			p := r.purchase(a, key)
			r.pay(a, s.url("/nft/1"), key) // a replay writes nothing more
			return r.pool, r.owner, a.ID, p.ID, want
		}
	}
	table := []ending{
		{
			name: "rule decline", atCreation: true,
			run: walletCase(func(*rig) agentOpts { return agentOpts{per: unit} }, func(r *rig, s *testSeller, a db.Agent) string {
				r.pay(a, s.url("/nft/1"), "e-1")
				return "e-1"
			}, "purchase.declined"),
			check: func(t *testing.T, p map[string]any) {
				d, _ := p["decline"].(map[string]any)
				if d["rule"] != budget.RulePerPurchaseCap || p["reason"] != "limit_exceeded" {
					t.Errorf("payload = %v, want the declining rule", p)
				}
			},
		},
		{
			name: "approved",
			run: walletCase(func(*rig) agentOpts { return agentOpts{} }, func(r *rig, s *testSeller, a db.Agent) string {
				r.pay(a, s.url("/nft/1"), "e-2")
				return "e-2"
			}, "purchase.approved"),
			check: func(t *testing.T, p map[string]any) {
				if p["amount"] != "1.50" || p["currency"] != "USDC" || p["status"] != "approved" || p["payment_ref"] == "" {
					t.Errorf("payload = %v", p)
				}
			},
		},
		{
			name: "declined after the reservation",
			run: walletCase(func(*rig) agentOpts { return agentOpts{payee: "0x000000000000000000000000000000000000dEaD"} }, func(r *rig, s *testSeller, a db.Agent) string {
				r.pay(a, s.url("/nft/1"), "e-3")
				return "e-3"
			}, "purchase.declined"),
			check: func(t *testing.T, p map[string]any) {
				if d, _ := p["decline"].(map[string]any); d["rule"] != purchases.RulePayee {
					t.Errorf("payload = %v, want the payee rule", p)
				}
			},
		},
		{
			name: "expired",
			run: func(t *testing.T) (*pgxpool.Pool, uuid.UUID, uuid.UUID, uuid.UUID, []string) {
				r := newRig(t)
				s := newSeller(t, r.anvil)
				a := r.agent(agentOpts{})
				crashAfterPaying(t, r, s, a, "e-4")
				r.clk.Advance(71 * time.Second)
				for range 2 {
					if err := r.rec.Once(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				return r.pool, r.owner, a.ID, r.purchase(a, "e-4").ID, []string{"purchase.expired"}
			},
		},
		{
			name: "paid without delivery",
			run: walletCase(func(*rig) agentOpts { return agentOpts{} }, func(r *rig, s *testSeller, a db.Agent) string {
				s.setMode(modeSettleThen500)
				r.pay(a, s.url("/nft/1"), "e-5")
				return "e-5"
			}, "purchase.paid_no_delivery"),
		},
		{
			name: "refunded",
			run: func(t *testing.T) (*pgxpool.Pool, uuid.UUID, uuid.UUID, uuid.UUID, []string) {
				c := newCheckoutRig(t)
				a := c.cardAgent(agentOpts{})
				_, p := c.approved(a)
				c.clk.Advance(48 * time.Hour)
				c.shop.refundOrder(c.orderOf(p.ID))
				rec := purchases.NewReconciler(c.co)
				c.checkRefunds(rec)
				c.checkRefunds(rec)
				return c.pool, c.owner, a.ID, p.ID, []string{"purchase.approved", "purchase.refunded"}
			},
		},
	}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {
			pool, owner, agent, purchase, want := tc.run(t)
			if got := eventTypes(t, pool, purchase); !reflect.DeepEqual(got, want) {
				t.Fatalf("events %v, want %v", got, want)
			}
			if n := purchaseActivityRows(t, pool, purchase); n != len(want) {
				t.Errorf("%d purchase activity rows, want %d", n, len(want))
			}
			var gotOwner, gotAgent uuid.UUID
			var payload []byte
			var at, changed time.Time
			err := pool.QueryRow(context.Background(), `select e.owner_id, e.agent_id, e.payload, e.created_at, case when $2 then p.created_at else p.updated_at end
				from events e join purchases p on p.id = e.purchase_id where e.purchase_id = $1 order by e.id desc limit 1`, purchase, tc.atCreation).Scan(&gotOwner, &gotAgent, &payload, &at, &changed)
			if err != nil {
				t.Fatal(err)
			}
			if gotOwner != owner || gotAgent != agent || !at.Equal(changed) {
				t.Errorf("event owner %s agent %s at %s, want %s, %s, at the purchase's change time %s", gotOwner, gotAgent, at, owner, agent, changed)
			}
			var p map[string]any
			if err := json.Unmarshal(payload, &p); err != nil || p["id"] != purchase.String() {
				t.Fatalf("payload %s: %v", payload, err)
			}
			if tc.check != nil {
				tc.check(t, p)
			}
		})
	}
}

// installCommitFault makes every transaction that inserts an event fail when it commits, which is after all of its
// own writes.
func installCommitFault(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, stmt := range []string{
		`create function events_commit_fault() returns trigger language plpgsql as $$ begin raise exception 'injected commit fault'; end $$`,
		`create constraint trigger events_commit_fault after insert on events deferrable initially deferred for each row execute function events_commit_fault()`,
	} {
		if _, err := pool.Exec(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEvents_B26_RolledBackChangeLeavesNoEvent(t *testing.T) {
	t.Run("rule decline", func(t *testing.T) {
		r := newRig(t)
		a := r.agent(agentOpts{per: unit})
		installCommitFault(t, r.pool)
		_, err := r.budget.Reserve(context.Background(), budget.Request{AgentID: a.ID, DedupeKey: "rb-1", Rail: "x402", Source: "wallet", SellerHost: "localhost", Currency: "USDC", AmountMicro: 1_500_000})
		if err == nil {
			t.Fatal("Reserve succeeded although the transaction could not commit")
		}
		if n, ev, act := r.purchaseCount(a), dbtest.Count(t, r.pool, `select count(*) from events`), dbtest.Count(t, r.pool, `select count(*) from activity where kind = 'purchase'`); n != 0 || ev != 0 || act != 0 {
			t.Fatalf("%d purchases, %d events, %d activity rows, want none", n, ev, act)
		}
	})
	t.Run("settlement", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{})
		crashAfterPaying(t, r, s, a, "rb-2")
		id := r.purchase(a, "rb-2").ID
		installCommitFault(t, r.pool)
		r.clk.Advance(71 * time.Second)
		if err := r.rec.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		p := r.purchase(a, "rb-2")
		if p.Status != "paying" || p.ReservationStatus != "reserved" || len(eventTypes(t, r.pool, id)) != 0 || purchaseActivityRows(t, r.pool, id) != 0 {
			t.Fatalf("after the failed settle: %+v, events %v", p, eventTypes(t, r.pool, id))
		}
		if _, err := r.pool.Exec(context.Background(), `drop trigger events_commit_fault on events`); err != nil {
			t.Fatal(err)
		}
		if err := r.rec.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := eventTypes(t, r.pool, id); !reflect.DeepEqual(got, []string{"purchase.expired"}) {
			t.Fatalf("events after the retry %v, want one expiry", got)
		}
	})
}

// The caller and the reconciler settle one purchase: one wins the compare-and-set, so one event and one row.
func TestEvents_B26_TwoSettlersOneEvent(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeSettleThen500)
	a := r.agent(agentOpts{})
	var first atomic.Bool
	r.chain.set(func(f *faultChain) {
		f.onInvalidate = func() { // the caller's, right before its own compare-and-set
			if !first.CompareAndSwap(false, true) {
				return
			}
			r.clk.Advance(71 * time.Second)
			if err := r.rec.Once(context.Background()); err != nil {
				t.Errorf("Once: %v", err)
			}
		}
	})

	if res := r.pay(a, s.url("/nft/1"), "two-ev-1"); res.Status != "paid_no_delivery" {
		t.Fatalf("caller's result = %+v", res)
	}
	r.pay(a, s.url("/nft/1"), "two-ev-1")
	id := r.purchase(a, "two-ev-1").ID
	if got := eventTypes(t, r.pool, id); !reflect.DeepEqual(got, []string{"purchase.paid_no_delivery"}) || purchaseActivityRows(t, r.pool, id) != 1 {
		t.Fatalf("events %v, %d activity rows, want one of each", got, purchaseActivityRows(t, r.pool, id))
	}
}

// The seller's reply never leaves the gateway in an event: a seller can echo the request body, which may hold the
// owner's delivery address.
func TestEvents_B26_PayloadHasNoSellerReply(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeSettleThen500)
	a := r.agent(agentOpts{})
	r.pay(a, s.url("/nft/1"), "reply-1")
	p := r.purchase(a, "reply-1")
	if !strings.Contains(p.Raw, "seller exploded after taking the money") {
		t.Fatalf("setup: the stored purchase has no seller reply: %s", p.Raw)
	}

	var payload, in, out string
	err := r.pool.QueryRow(context.Background(), `select e.payload::text, a.input::text, a.output::text from events e, activity a
		where e.purchase_id = $1 and a.kind = 'purchase' and a.input->>'purchase_id' = $1::text`, p.ID).Scan(&payload, &in, &out)
	if err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{"event payload": payload, "activity input": in, "activity output": out} {
		if strings.Contains(text, "exploded") || strings.Contains(text, "seller_response") || strings.Contains(text, "settlement") {
			t.Errorf("the %s carries the seller's reply: %s", what, text)
		}
	}
}

// holdAgentLock locks the agent's row in an open transaction, as Reserve does across a balance read or an onboarding
// does across an issuer call, until the test ends or release is called.
func holdAgentLock(t *testing.T, r *rig, agent uuid.UUID) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.New(tx).LockAgent(ctx, agent); err != nil {
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(ctx) }
	t.Cleanup(release)
	return release
}

// The event and activity inserts check their foreign keys on the agent row, which must not queue behind the agent
// lock: a settle that waited could deadlock with the next Reserve, or run out the five seconds it is given.
func TestEvents_B26_EndingDoesNotWaitOnTheAgentLock(t *testing.T) {
	const bound = 2 * time.Second
	t.Run("settlement", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{})
		crashAfterPaying(t, r, s, a, "lock-1")
		holdAgentLock(t, r, a.ID)
		r.clk.Advance(71 * time.Second)

		start := time.Now()
		if err := r.rec.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took > bound {
			t.Errorf("the settle took %s with the agent locked, want under %s", took, bound)
		}
		if p := r.purchase(a, "lock-1"); p.Status != "expired" || len(eventTypes(t, r.pool, p.ID)) != 1 {
			t.Errorf("purchase %+v, want expired with its event", p)
		}
	})
	t.Run("abandon", func(t *testing.T) {
		r := newRig(t)
		s := newSeller(t, r.anvil)
		a := r.agent(agentOpts{})
		r.chain.set(func(f *faultChain) {
			f.signErr = errors.New("signer exploded")
			f.beforeSign = func(context.Context) { holdAgentLock(t, r, a.ID) } // after Reserve has let go of the agent
		})

		start := time.Now()
		res := r.pay(a, s.url("/nft/1"), "lock-2")
		if took := time.Since(start); took > bound {
			t.Errorf("the abandon took %s with the agent locked, want under %s", took, bound)
		}
		if p := r.purchase(a, "lock-2"); res.Status != "declined" || len(eventTypes(t, r.pool, p.ID)) != 1 {
			t.Errorf("result %+v, purchase %+v, want declined with its event", res, p)
		}
	})
}
