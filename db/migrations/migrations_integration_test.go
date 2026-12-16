//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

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

// ADR 0097: the migration numbers the events already written in their old delivery order (created_at, then ID), and
// an event written after it gets a higher number.
func TestMigration_EventSeq_BackfillsInOldOrder(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	if _, err := pool.Exec(ctx, `drop schema public cascade; create schema public;`); err != nil {
		t.Fatal(err)
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 12); err != nil {
		t.Fatal(err)
	}
	var purchase string
	err = pool.QueryRow(ctx, `with o as (insert into owners (email, password_hash) values ('a@b.co', 'x') returning id),
		a as (insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref)
			select id, 'bot', '\x01', 'alw_', '0x01', 'ref' from o returning id)
		insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status)
		select id, 'shop.test', 'x402', 'wallet', 'k1', 1, 'USD', 'approved' from a returning id`).Scan(&purchase)
	if err != nil {
		t.Fatal(err)
	}
	// Written in an order that is neither the ID order nor the time order; two share a time, so the ID breaks the tie.
	rows := []struct{ id, typ, at string }{
		{"00000000-0000-7000-8000-000000000003", "purchase.approved", "2026-01-01T00:00:02Z"},
		{"00000000-0000-7000-8000-000000000001", "purchase.declined", "2026-01-01T00:00:03Z"},
		{"00000000-0000-7000-8000-000000000004", "purchase.expired", "2026-01-01T00:00:01Z"},
		{"00000000-0000-7000-8000-000000000002", "purchase.refunded", "2026-01-01T00:00:02Z"},
	}
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `insert into events (id, owner_id, agent_id, purchase_id, type, payload, created_at)
			select $1, a.owner_id, a.id, p.id, $2, '{}', $3 from purchases p join agents a on a.id = p.agent_id where p.id = $4`,
			r.id, r.typ, r.at, purchase); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.UpTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	seqRows, err := pool.Query(ctx, `select type from events order by seq`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(seqRows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"purchase.expired", "purchase.refunded", "purchase.approved", "purchase.declined"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("seq order = %v, want %v", got, want)
	}
	if n := dbtest.Count(t, pool, `select count(*) from events where seq between 1 and 4`); n != 4 {
		t.Fatalf("%d events numbered 1 to 4, want 4", n)
	}
	var next int64
	if err := pool.QueryRow(ctx, `insert into events (owner_id, agent_id, purchase_id, type, payload)
		select a.owner_id, a.id, p.id, 'purchase.awaiting_confirmation', '{}' from purchases p join agents a on a.id = p.agent_id
		where p.id = $1 returning seq`, purchase).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next != 5 {
		t.Fatalf("the next event got seq %d, want 5", next)
	}
	if _, err := pool.Exec(ctx, `update events set seq = 9 where seq = 5`); sqlState(err) != "428C9" {
		t.Fatalf("writing seq: %v, want it refused (generated always)", err)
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

// ADR 0099: the agents already written are gateway-held and keep their key reference; an owner-held agent has no key
// reference, and the other kinds always have one.
func TestMigration_WalletCustody_ExistingAgentsAreGateway(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	if _, err := pool.Exec(ctx, `drop schema public cascade; create schema public;`); err != nil {
		t.Fatal(err)
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `insert into owners (email, password_hash) values ('a@b.co', 'x') returning id`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref)
		values ($1, 'bot', '\x01', 'alw_', '0x01', 'ref')`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 14); err != nil {
		t.Fatal(err)
	}
	var custody, ref string
	if err := pool.QueryRow(ctx, `select wallet_custody, wallet_key_ref from agents`).Scan(&custody, &ref); err != nil {
		t.Fatal(err)
	}
	if custody != "gateway" || ref != "ref" {
		t.Fatalf("existing agent: custody %q ref %q, want gateway and its old ref", custody, ref)
	}
	insert := `insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref, wallet_custody)
		values ($1, 'b', $2, 'alw_', $3, $4, $5)`
	cases := []struct {
		name, custody string
		ref           *string
		code          string
	}{
		{"owner-held with no key", "owner", nil, ""},
		{"owner-held with a key", "owner", &ref, "23514"},
		{"gateway-held with no key", "gateway", nil, "23514"},
		{"provider-held with no account", "provider", nil, "23514"},
		{"an unknown kind", "bank", &ref, "23514"},
	}
	for i, c := range cases {
		_, err := pool.Exec(ctx, insert, owner, []byte{byte(i + 2)}, fmt.Sprintf("0x%02d", i+2), c.ref, c.custody)
		if got := sqlState(err); got != c.code {
			t.Errorf("%s: SQLSTATE %q (%v), want %q", c.name, got, err, c.code)
		}
	}
}
