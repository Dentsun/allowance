//go:build integration

package api_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/dbtest"
)

func TestSweepIdempotency_DropsOnlyRepliesPastTheRetentionWindow(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	insert := func(key string, age time.Duration) {
		t.Helper()
		_, err := pool.Exec(context.Background(),
			`insert into idempotency (owner_id, key, route, request_hash, status_code, response, created_at) values ($1, $2, 'POST /v1/agents', '\x00', 201, '\x00', $3)`,
			uuid.New(), key, now.Add(-age))
		if err != nil {
			t.Fatal(err)
		}
	}
	insert("old", api.IdempotencyRetention+time.Second)
	insert("edge", api.IdempotencyRetention-time.Second)
	insert("new", time.Minute)

	n, err := api.SweepIdempotency(context.Background(), pool, clock.NewFake(now))
	if err != nil || n != 1 {
		t.Fatalf("swept %d, %v; want 1", n, err)
	}
	var keys []string
	rows, err := pool.Query(context.Background(), `select key from idempotency order by key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if len(keys) != 2 || keys[0] != "edge" || keys[1] != "new" {
		t.Errorf("kept %v, want edge and new", keys)
	}
}

func TestRunIdempotencySweep_SweepsAtStartNotOnlyAfterTheFirstInterval(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(context.Background(),
		`insert into idempotency (owner_id, key, route, request_hash, status_code, response, created_at) values ($1, 'stale', 'POST /v1/agents', '\x00', 201, '\x00', $2)`,
		uuid.New(), now.Add(-api.IdempotencyRetention-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { api.RunIdempotencySweep(ctx, pool, clock.NewFake(now), time.Hour); close(done) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(context.Background(), `select count(*) from idempotency`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the stale reply was still there 10 seconds after start, with a one-hour interval")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
