//go:build integration

package main

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/wallet"
)

const (
	unit      = int64(1_000_000)
	masterKey = "reset-test-master-key-32-bytes!!"
)

// fixture is a local test database and the shared Anvil, with the reset's environment pointing at both. Only the
// testcontainers database is ever rebuilt: its name is the one the confirmation carries.
type fixture struct {
	t     *testing.T
	url   string
	anvil *chaintest.Chain
	pool  common.Address // the faucet pool the sweep pays, new per test so its balance starts at zero
	owner uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := dbtest.URL(t)
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	anvil := chaintest.New(t)
	poolKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	// The gateway is down: its address refuses connections.
	down := httptest.NewServer(nil)
	down.Close()
	for k, v := range map[string]string{
		"ALLOWANCE_DATABASE_URL": url, "ALLOWANCE_RESET_CONFIRM": cfg.Database, "ALLOWANCE_GATEWAY_URL": down.URL,
		"ALLOWANCE_JWT_KEY": strings.Repeat("j", 32), "ALLOWANCE_MASTER_KEY": masterKey,
		"ALLOWANCE_CHAIN_RPC_URL": anvil.URL, "ALLOWANCE_CHAIN_ID": "31337", "ALLOWANCE_TOKEN_ADDRESS": chaintest.Token.Hex(),
		"ALLOWANCE_FAUCET_KEY": hex.EncodeToString(crypto.FromECDSA(poolKey)), "ALLOWANCE_RELAYER_KEY": "",
		"ALLOWANCE_ENV": "", "ALLOWANCE_HOSTED": "", "ALLOWANCE_REAL_MONEY": "", "ALLOWANCE_PUBLIC_URL": "", "ALLOWANCE_MODEL_API_KEY": "",
		"ALLOWANCE_SELLER_HTTP_HOSTS": "", "ALLOWANCE_PAYMENT_PROVIDERS": "", "ALLOWANCE_ISSUER_DRIZZLE_URL": "",
	} {
		t.Setenv(k, v)
	}
	f := &fixture{t: t, url: url, anvil: anvil, pool: crypto.PubkeyToAddress(poolKey.PublicKey)}
	f.newOwner()
	return f
}

// newOwner stores the owner the next agents belong to; a rebuild drops the one before.
func (f *fixture) newOwner() {
	f.t.Helper()
	f.withPool(func(q *db.Queries, _ *pgxpool.Pool) {
		owner, err := q.CreateOwner(context.Background(), db.CreateOwnerParams{Email: uuid.NewString() + "@example.com", PasswordHash: "x"})
		if err != nil {
			f.t.Fatal(err)
		}
		f.owner = owner.ID
	})
}

// withPool opens a fresh pool for one step and closes it after, so no statement cached before a rebuild is reused.
func (f *fixture) withPool(fn func(*db.Queries, *pgxpool.Pool)) {
	f.t.Helper()
	pool, err := pgxpool.New(context.Background(), f.url)
	if err != nil {
		f.t.Fatal(err)
	}
	defer pool.Close()
	fn(db.New(pool), pool)
}

// agent stores an agent with its own sealed wallet key, as the gateway does, and mints micros to its wallet.
func (f *fixture) agent(micros int64) string {
	f.t.Helper()
	key, err := wallet.NewKey()
	if err != nil {
		f.t.Fatal(err)
	}
	ks, err := wallet.NewKeystore([]byte(masterKey), "wallet keys")
	if err != nil {
		f.t.Fatal(err)
	}
	ref := uuid.NewString()
	sealed, err := wallet.SealKey(ks, ref, key.Private)
	if err != nil {
		f.t.Fatal(err)
	}
	f.withPool(func(q *db.Queries, _ *pgxpool.Pool) {
		ctx := context.Background()
		a, err := q.CreateAgent(ctx, db.CreateAgentParams{OwnerID: f.owner, Name: "a", KeyHash: []byte(ref), KeyPrefix: "alw_test", WalletAddress: key.Address, WalletKeyRef: &ref, WalletCustody: "gateway"})
		if err == nil {
			err = q.CreateWalletKey(ctx, db.CreateWalletKeyParams{Ref: ref, AgentID: a.ID, KeyEnc: sealed})
		}
		if err == nil {
			_, err = q.InsertActivity(ctx, db.InsertActivityParams{AgentID: a.ID, Kind: "test", Input: []byte(`{}`), Output: []byte(`{}`)})
		}
		if err != nil {
			f.t.Fatal(err)
		}
	})
	if micros > 0 {
		f.anvil.Mint(f.t, key.Address, micros)
	}
	return key.Address
}

func (f *fixture) count(table string) int {
	f.t.Helper()
	var n int
	f.withPool(func(_ *db.Queries, pool *pgxpool.Pool) { n = dbtest.Count(f.t, pool, "select count(*) from "+table) })
	return n
}

func (f *fixture) run(o options) summary {
	f.t.Helper()
	s, err := run(context.Background(), o)
	if err != nil {
		f.t.Fatalf("run: %v", err)
	}
	return s
}

func TestReset_RebuildsSchemaAndKeepsActivityTrigger(t *testing.T) {
	f := newFixture(t)
	f.agent(0)
	var dials atomic.Int32
	f.run(options{dial: countingDial(&dials)})
	if dials.Load() == 0 {
		t.Fatal("the reset opened no connection through the dial it was given, so the refusal tests' count proves nothing")
	}
	if n := f.count("agents"); n != 0 {
		t.Fatalf("%d agents after the reset, want none", n)
	}

	f.withPool(func(_ *db.Queries, pool *pgxpool.Pool) {
		ctx := context.Background()
		rows, err := pool.Query(ctx, "select tgname from pg_trigger where tgrelid = 'activity'::regclass and not tgisinternal order by tgname")
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"activity_no_truncate", "activity_no_update_or_delete"}; !slices.Equal(names, want) {
			t.Fatalf("activity triggers after the reset %v, want %v", names, want)
		}
	})
	// Row triggers fire only on rows, so the rebuilt table gets one before each statement is tried.
	f.newOwner()
	f.agent(0)
	for _, stmt := range []string{"update activity set kind = 'changed'", "delete from activity", "truncate activity"} {
		f.withPool(func(_ *db.Queries, pool *pgxpool.Pool) {
			_, err := pool.Exec(context.Background(), stmt)
			if err == nil || !strings.Contains(err.Error(), "activity is insert-only") {
				t.Errorf("%s on the rebuilt activity: %v, want the insert-only refusal", stmt, err)
			}
		})
	}
	if n := f.count("activity"); n != 1 {
		t.Errorf("%d activity rows, want the one written after the reset", n)
	}
}

func TestReset_SweepsWalletsBeforeRebuild(t *testing.T) {
	f := newFixture(t)
	a, b := f.agent(3*unit), f.agent(5*unit)
	f.agent(0)
	s := f.run(options{pollEvery: 100 * time.Millisecond})
	if want := (summary{Swept: 2, SweptMicro: 8 * unit}); s != want {
		t.Errorf("summary %+v, want %+v", s, want)
	}
	if got := f.anvil.BalanceOf(t, f.pool.Hex()); got != 8*unit {
		t.Errorf("the pool holds %d, want the 8 USDC swept", got)
	}
	for _, w := range []string{a, b} {
		if got := f.anvil.BalanceOf(t, w); got != 0 {
			t.Errorf("an agent wallet still holds %d", got)
		}
	}
	if n := f.count("agents"); n != 0 {
		t.Errorf("%d agents after the reset, want none", n)
	}
}

// ADR 0099: the reset holds no key for an owner-held wallet; it sweeps the gateway-held ones and leaves the owner's
// money where it is.
func TestReset_LeavesOwnerHeldWalletsAlone(t *testing.T) {
	f := newFixture(t)
	f.agent(3 * unit)
	key, err := wallet.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	f.withPool(func(q *db.Queries, _ *pgxpool.Pool) {
		if _, err := q.CreateAgent(context.Background(), db.CreateAgentParams{OwnerID: f.owner, Name: "held", KeyHash: []byte(key.Address), KeyPrefix: "alw_test", WalletAddress: key.Address, WalletCustody: "owner"}); err != nil {
			t.Fatal(err)
		}
	})
	f.anvil.Mint(t, key.Address, 4*unit)
	s := f.run(options{pollEvery: 100 * time.Millisecond})
	if want := (summary{Swept: 1, SweptMicro: 3 * unit}); s != want {
		t.Errorf("summary %+v, want %+v", s, want)
	}
	if got := f.anvil.BalanceOf(t, key.Address); got != 4*unit {
		t.Errorf("the owner's wallet holds %d, want its 4 USDC untouched", got)
	}
}

// neverLands answers as a relayer would and sends nothing, so no sweep is ever confirmed.
type neverLands struct{ calls atomic.Int32 }

func (n *neverLands) Mode() string { return "never" }

func (n *neverLands) Relay(context.Context, wallet.Authorization, []byte) (common.Hash, error) {
	n.calls.Add(1)
	return common.Hash{1}, nil
}

func TestReset_SweepDeadline_WritesOffAndCounts(t *testing.T) {
	f := newFixture(t)
	a, b := f.agent(3*unit), f.agent(5*unit)
	relayer := &neverLands{}
	s := f.run(options{relayer: relayer, deadline: 2 * time.Second, pollEvery: 200 * time.Millisecond})
	if want := (summary{WrittenOff: 2, WrittenOffMicro: 8 * unit}); s != want {
		t.Errorf("summary %+v, want %+v", s, want)
	}
	if relayer.calls.Load() != 2 {
		t.Errorf("relayed %d sweeps, want 2", relayer.calls.Load())
	}
	if got := f.anvil.BalanceOf(t, a) + f.anvil.BalanceOf(t, b); got != 8*unit {
		t.Errorf("the wallets hold %d, want the 8 USDC written off left where they were", got)
	}
	if n := f.count("agents"); n != 0 {
		t.Errorf("%d agents after the reset, want none: a write-off still rebuilds", n)
	}
}

func TestReset_Duplicate_SecondRunChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.agent(2 * unit)
	if s := f.run(options{pollEvery: 100 * time.Millisecond}); s.Swept != 1 {
		t.Fatalf("first run %+v, want one agent swept", s)
	}
	if s := f.run(options{pollEvery: 100 * time.Millisecond}); s != (summary{}) {
		t.Errorf("second run %+v, want nothing swept or written off", s)
	}
	if got := f.anvil.BalanceOf(t, f.pool.Hex()); got != 2*unit {
		t.Errorf("the pool holds %d after two runs, want the 2 USDC of the first", got)
	}
	if n := f.count("goose_db_version"); n == 0 {
		t.Error("no migration recorded after the second rebuild")
	}
}
