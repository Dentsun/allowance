//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/db/migrations"
	"github.com/Dentsun/allowance/internal/dbtest"
)

func versionRows(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `select count(*) from goose_db_version where version_id = 1`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestUp_Integration_SecondRunIsANoOp(t *testing.T) {
	pool := dbtest.New(t)
	if err := migrations.Up(context.Background(), pool); err != nil {
		t.Fatalf("second Up: %v", err)
	}
	if got := versionRows(t, pool); got != 1 {
		t.Errorf("version 1 recorded %d times, want 1", got)
	}
}

func TestUp_Integration_ConcurrentStartsApplyEachMigrationOnce(t *testing.T) {
	ctx := context.Background()
	url := dbtest.URL(t)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `drop schema public cascade; create schema public;`); err != nil {
		t.Fatal(err)
	}

	const starts = 12
	pools := make([]*pgxpool.Pool, starts)
	for i := range pools {
		if pools[i], err = pgxpool.New(ctx, url); err != nil {
			t.Fatal(err)
		}
		defer pools[i].Close()
	}
	var wg sync.WaitGroup
	errs := make([]error, starts)
	release := make(chan struct{})
	for i := range pools {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
			errs[i] = migrations.Up(ctx, pools[i])
		}()
	}
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("start %d: %v", i, err)
		}
	}
	if got := versionRows(t, admin); got != 1 {
		t.Errorf("version 1 recorded %d times, want 1", got)
	}
}

func TestSchema_Integration_HasEveryTable(t *testing.T) {
	pool := dbtest.New(t)
	want := []string{
		"activity", "agent_issuer_links", "agents", "allowed_sellers", "events", "faucet_days", "faucet_grants", "idempotency", "issuer_connections",
		"limit_usage", "owner_profiles", "owner_webhooks", "owners", "purchases", "reservations", "rules", "seller_descriptors", "tasks",
		"wallet_keys", "withdrawals",
	}
	rows, err := pool.Query(context.Background(),
		`select table_name from information_schema.tables where table_schema = 'public' and table_name <> 'goose_db_version' order by 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("tables = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tables = %v, want %v", got, want)
		}
	}
}

// ADR 0026: the hourly sweep deletes stored replies by created_at, which an index serves.
func TestMigrations_IdempotencyCreatedAtIndexExists(t *testing.T) {
	pool := dbtest.New(t)
	rows, err := pool.Query(context.Background(),
		`select indexdef from pg_indexes where tablename = 'idempotency' and indexname = 'idempotency_created_at_idx'`)
	if err != nil {
		t.Fatal(err)
	}
	defs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || !strings.Contains(defs[0], "(created_at)") {
		t.Fatalf("index definitions = %q, want one on (created_at)", defs)
	}
}

// ADR 0070: a link may be a pending intent, a link written without a status is active, and the intent keeps what the
// recovery job needs.
func TestMigrations_LinkStatusAllowsPending(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	var def string
	if err := pool.QueryRow(ctx, `select pg_get_constraintdef(oid) from pg_constraint
		where conrelid = 'agent_issuer_links'::regclass and conname = 'agent_issuer_links_status_check'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "'pending'") || !strings.Contains(def, "'active'") || !strings.Contains(def, "'closed'") {
		t.Errorf("status check %q, want pending beside the old statuses", def)
	}

	var ownerID, agentID, connID string
	if err := pool.QueryRow(ctx, `insert into owners (email, password_hash) values ('a@b.co', 'x') returning id`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref)
		values ($1, 'bot', '\x01', 'alw_', '0x01', 'ref') returning id`, ownerID).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into issuer_connections (owner_id, issuer, base_url, client_id, secret_enc, issuer_account_id)
		values ($1, 'drizzle', 'http://issuer.test', 'c', '\x01', 'acct') returning id`, ownerID).Scan(&connID); err != nil {
		t.Fatal(err)
	}
	var status string
	var opening int64
	var attempts int
	var requested *string
	if err := pool.QueryRow(ctx, `insert into agent_issuer_links (agent_id, connection_id) values ($1, $2)
		returning status, opening_micros, requested_at::text, onboard_attempts`, agentID, connID).Scan(&status, &opening, &requested, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "active" || opening != 0 || requested != nil || attempts != 0 {
		t.Errorf("a link without a status: %q, opening %d, requested %v, attempts %d; want active, 0, null, 0", status, opening, requested, attempts)
	}
	if _, err := pool.Exec(ctx, `update agent_issuer_links set status = 'pending' where agent_id = $1`, agentID); err != nil {
		t.Errorf("a pending link: %v", err)
	}
	if _, err := pool.Exec(ctx, `update agent_issuer_links set status = 'lost' where agent_id = $1`, agentID); sqlState(err) != "23514" {
		t.Errorf("an unknown status: %v, want a check violation", err)
	}
}

// ADR 0074: the country is empty or two capital letters, the same rule the shop applies.
func TestMigrations_OwnerProfilesCountryCheck(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	var ownerID string
	if err := pool.QueryRow(ctx, `insert into owners (email, password_hash) values ('a@b.co', 'x') returning id`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	upsert := `insert into owner_profiles (owner_id, country) values ($1, $2)
		on conflict (owner_id) do update set country = excluded.country`
	for _, bad := range []string{"usa", "U", "us", "USA"} {
		if _, err := pool.Exec(ctx, upsert, ownerID, bad); sqlState(err) != "23514" {
			t.Errorf("country %q: %v, want a check violation", bad, err)
		}
	}
	for _, good := range []string{"", "US"} {
		if _, err := pool.Exec(ctx, upsert, ownerID, good); err != nil {
			t.Errorf("country %q: %v", good, err)
		}
	}
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestSchema_Integration_SafetyConstraints(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)

	var ownerID, agentID, purchaseID string
	if err := pool.QueryRow(ctx, `insert into owners (email, password_hash) values ('a@b.co', 'x') returning id`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref)
		values ($1, 'bot', '\x01', 'alw_', '0x01', 'ref') returning id`, ownerID).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	insertPurchase := `insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status)
		values ($1, 'shop.test', 'x402', 'wallet', 'k1', 1, 'USD', 'reserved') returning id`
	if err := pool.QueryRow(ctx, insertPurchase, agentID).Scan(&purchaseID); err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		name string
		sql  string
		args []any
		code string
	}{
		{"second purchase with one dedupe key", insertPurchase, []any{agentID}, "23505"},
		{"second reservation for one purchase", `insert into reservations (agent_id, purchase_id, source, amount_micro, usage_date)
			values ($1, $2, 'wallet', 1, current_date)`, []any{agentID, purchaseID}, ""},
		{"negative usage", `insert into limit_usage (agent_id, usage_date, used_micro) values ($1, current_date, -1)`, []any{agentID}, "23514"},
		{"duplicate owner email", `insert into owners (email, password_hash) values ('a@b.co', 'x')`, nil, "23505"},
		{"uppercase owner email", `insert into owners (email, password_hash) values ('C@B.CO', 'x')`, nil, "23514"},
		// ADR 0040: one open task per agent.
		{"second open task for one agent", `insert into tasks (agent_id, prompt, brain) values ($1, 'p', 'llm')`, []any{agentID}, ""},
		{"unknown brain", `insert into tasks (agent_id, prompt, brain, status) values ($1, 'p', 'gpt', 'done')`, []any{agentID}, "23514"},
		{"withdrawal with an unknown status", `insert into withdrawals (agent_id, to_address, amount_micro, nonce, status, idempotency_key, valid_before)
			values ($1, '0x02', 1, $2, 'lost', 'w0', now())`, []any{agentID, make([]byte, 32)}, "23514"},
		{"withdrawal with a 31-byte nonce", `insert into withdrawals (agent_id, to_address, amount_micro, nonce, idempotency_key, valid_before)
			values ($1, '0x02', 1, $2, 'w1', now())`, []any{agentID, make([]byte, 31)}, "23514"},
		{"second withdrawal with one idempotency key", `insert into withdrawals (agent_id, to_address, amount_micro, nonce, idempotency_key, valid_before)
			values ($1, '0x02', 1, $2, 'w2', now())`, []any{agentID, make([]byte, 32)}, ""},
		{"negative faucet day count", `insert into faucet_days (usage_date, granted) values ('2026-01-01', -1)`, nil, "23514"},
		{"faucet grant with an unknown status", `insert into faucet_grants (id, agent_id, amount_micro, nonce, usage_date, status)
			values (gen_random_uuid(), $1, 1, $2, current_date, 'lost')`, []any{agentID, make([]byte, 32)}, "23514"},
		{"faucet grant of zero", `insert into faucet_grants (id, agent_id, amount_micro, nonce, usage_date)
			values (gen_random_uuid(), $1, 0, $2, current_date)`, []any{agentID, make([]byte, 32)}, "23514"},
		{"faucet grant with a 31-byte nonce", `insert into faucet_grants (id, agent_id, amount_micro, nonce, usage_date)
			values (gen_random_uuid(), $1, 1, $2, current_date)`, []any{agentID, make([]byte, 31)}, "23514"},
		// ADR 0090: a waiting purchase is a status of its own, and the confirm amount is never negative.
		{"purchase with an unknown status", `insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status)
			values ($1, 'shop.test', 'x402', 'wallet', 'k-unknown', 1, 'USD', 'waiting')`, []any{agentID}, "23514"},
		{"purchase awaiting confirmation", `insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status, needs_confirmation)
			values ($1, 'shop.test', 'x402', 'wallet', 'k-waiting', 1, 'USD', 'awaiting_confirmation', true)`, []any{agentID}, ""},
		{"negative confirm amount", `insert into rules (agent_id, per_purchase_micro, daily_micro, confirm_above_micro) values ($1, 1, 1, -1)`, []any{agentID}, "23514"},
		{"second faucet grant for one agent", `insert into faucet_grants (id, agent_id, amount_micro, nonce, usage_date)
			values (gen_random_uuid(), $1, 1, $2, current_date)`, []any{agentID, make([]byte, 32)}, ""},
	}
	if _, err := pool.Exec(ctx, `insert into faucet_days (usage_date) values (current_date)`); err != nil {
		t.Fatal(err)
	}
	// A case with no code must succeed once; its second insert is the 23505 case.
	for _, c := range checks {
		_, err := pool.Exec(ctx, c.sql, c.args...)
		if c.code == "" {
			if err != nil {
				t.Fatalf("%s: first insert failed: %v", c.name, err)
			}
			_, err = pool.Exec(ctx, c.sql, c.args...)
			c.code = "23505"
		}
		if got := sqlState(err); got != c.code {
			t.Errorf("%s: SQLSTATE %q (%v), want %s", c.name, got, err, c.code)
		}
	}
}
