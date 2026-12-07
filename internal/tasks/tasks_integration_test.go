//go:build integration

package tasks_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/tasks"
)

var defaults = tasks.Limits{Steps: 30, Duration: 300 * time.Second, CostMicro: 500_000}

type rig struct {
	t     *testing.T
	pool  *pgxpool.Pool
	q     *db.Queries
	clk   *clock.Fake
	svc   *tasks.Service
	agent uuid.UUID
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool := dbtest.New(t)
	q := db.New(pool)
	ctx := context.Background()
	owner, err := q.CreateOwner(ctx, db.CreateOwnerParams{Email: uuid.NewString() + "@example.com", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	u := uuid.NewString()
	a, err := q.CreateAgent(ctx, db.CreateAgentParams{OwnerID: owner.ID, Name: "a", KeyHash: []byte(u), KeyPrefix: "alw_test", WalletAddress: "0x" + u, WalletKeyRef: u})
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	return &rig{t: t, pool: pool, q: q, clk: clk, svc: tasks.New(clk, defaults), agent: a.ID}
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func TestTask_TimeLimit_SweepEnds(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.svc.Create(ctx, r.q, r.agent, "p", tasks.BrainScript, tasks.Limits{Steps: 30, Duration: 60 * time.Second, CostMicro: 500_000}); err != nil {
		t.Fatal(err)
	}
	task, err := r.svc.Claim(ctx, r.q, r.agent)
	if err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(59 * time.Second)
	if n, err := r.svc.Sweep(ctx, r.q); err != nil || n != 0 {
		t.Fatalf("sweep before the limit ended %d, %v", n, err)
	}
	r.clk.Advance(2 * time.Second)
	if n, err := r.svc.Sweep(ctx, r.q); err != nil || n != 1 {
		t.Fatalf("sweep after the limit ended %d, %v; want 1", n, err)
	}
	got, err := r.q.GetTaskForAgent(ctx, db.GetTaskForAgentParams{ID: task.ID, AgentID: r.agent})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != tasks.StatusLimitReached || got.EndedAt == nil || !got.EndedAt.Equal(r.clk.Now()) {
		t.Fatalf("task = %s ended %v, want limit_reached at %v", got.Status, got.EndedAt, r.clk.Now())
	}
	rows := `select count(*) from activity where task_id = $1 and kind = 'task' and input->>'event' = 'limit_reached'`
	if n := r.count(rows, task.ID); n != 1 {
		t.Fatalf("%d limit_reached rows, want 1", n)
	}
	if n, err := r.svc.Sweep(ctx, r.q); err != nil || n != 0 {
		t.Fatalf("a second sweep ended %d, %v", n, err)
	}
	if n := r.count(rows, task.ID); n != 1 {
		t.Fatalf("%d limit_reached rows after a second sweep, want 1", n)
	}
}

func TestTask_OneOpenPerAgent(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.svc.Create(ctx, r.q, r.agent, "first", tasks.BrainLLM, defaults); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Create(ctx, r.q, r.agent, "second", tasks.BrainLLM, defaults); !errors.Is(err, tasks.ErrOpen) {
		t.Fatalf("second open task: %v, want ErrOpen", err)
	}
	if _, err := r.pool.Exec(ctx, `insert into tasks (agent_id, prompt, brain) values ($1, 'raw', 'llm')`, r.agent); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Fatalf("raw second open insert: %v, want 23505", err)
	}
	if _, err := r.svc.Step(ctx, r.q, r.agent); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Finish(ctx, r.q, r.agent, "all done"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Create(ctx, r.q, r.agent, "third", tasks.BrainLLM, defaults); err != nil {
		t.Fatalf("a new task after done: %v", err)
	}
}

func TestActivity_UpdateAndDeleteRefused(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if err := r.svc.Record(ctx, r.q, tasks.Entry{AgentID: r.agent, Kind: tasks.KindToolCall, Tool: "get_budget"}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`update activity set tool = 'changed'`,
		`delete from activity`,
		`truncate activity`,
	} {
		if _, err := r.pool.Exec(ctx, stmt); err == nil || !strings.Contains(err.Error(), "insert-only") {
			t.Errorf("%s as the table owner: %v, want refused", stmt, err)
		}
	}
	if n := r.count(`select count(*) from activity where tool = 'get_budget'`); n != 1 {
		t.Fatalf("%d rows left, want the 1 recorded", n)
	}
}

func TestActivity_RedactsSecrets(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	key := "alw_" + strings.Repeat("Zz9", 14) + "q"
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl"
	in := map[string]any{"body": `{"client_secret":"x-secret-x","key":"` + key + `"}`, "card": "4242 4242 4242 4242", "token": jwt}
	out := map[string]any{"header": "Authorization: Bearer x-bearer-x"}
	if err := r.svc.Record(ctx, r.q, tasks.Entry{AgentID: r.agent, Kind: tasks.KindToolCall, Tool: "pay_x402", Input: in, Output: out}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := r.pool.QueryRow(ctx, `select input::text || output::text from activity where agent_id = $1`, r.agent).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{key, "4242 4242", jwt, "x-secret-x", "x-bearer-x"} {
		if strings.Contains(stored, secret) {
			t.Errorf("%q stored: %s", secret, stored)
		}
	}
}
