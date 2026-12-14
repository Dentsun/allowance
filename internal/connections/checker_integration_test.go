//go:build integration

package connections_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/wallet"
)

var t0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

type rig struct {
	t       *testing.T
	q       *db.Queries
	clk     *clock.Fake
	secrets wallet.Keystore
	fake    *fake.Fake
	checker *connections.Checker
	owner   uuid.UUID
}

func newRig(t *testing.T, v issuer.Verifier) *rig {
	t.Helper()
	pool := dbtest.New(t)
	secrets, err := wallet.NewKeystore([]byte("unit-test-master-key-0123456789abc"), "issuer secrets")
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(t0)
	f := fake.New(clk)
	if v == nil {
		v = f
	}
	q := db.New(pool)
	o, err := q.CreateOwner(context.Background(), db.CreateOwnerParams{Email: "a@example.com", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, q: q, clk: clk, secrets: secrets, fake: f, owner: o.ID,
		checker: connections.NewChecker(pool, secrets, map[string]issuer.Verifier{drizzle.Name: v}, clk, time.Minute)}
}

// link stores a connection for c the way the API does and returns its row.
func (r *rig) link(c issuer.Connection) db.IssuerConnection {
	r.t.Helper()
	sealed, err := r.secrets.Seal([]byte(c.Secret), connections.SecretAAD(r.owner, drizzle.Name))
	if err != nil {
		r.t.Fatal(err)
	}
	row, err := r.q.UpsertIssuerConnection(context.Background(), db.UpsertIssuerConnectionParams{
		OwnerID: r.owner, Issuer: drizzle.Name, BaseUrl: "http://issuer.test", ClientID: c.ClientID, SecretEnc: sealed, IssuerAccountID: c.AccountID,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *rig) row() db.IssuerConnection {
	r.t.Helper()
	row, err := r.q.GetIssuerConnection(context.Background(), db.GetIssuerConnectionParams{OwnerID: r.owner, Issuer: drizzle.Name})
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *rig) check() {
	r.t.Helper()
	if err := r.checker.Once(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

// TestCheck_Revoked_MarksBroken covers B21: the owner revokes the key pair at the issuer, the next check marks the
// connection broken, and linking a new pair restores it.
func TestCheck_Revoked_MarksBroken(t *testing.T) {
	r := newRig(t, nil)
	conn := r.fake.Connect(0)
	r.link(conn)

	r.check()
	row := r.row()
	if row.Status != "active" || row.CheckedAt == nil || !row.CheckedAt.Equal(t0) {
		t.Fatalf("after a good check: %s, checked_at %v; want active at %v", row.Status, row.CheckedAt, t0)
	}

	r.fake.Revoke(conn)
	r.clk.Advance(5 * time.Minute)
	r.check()
	row = r.row()
	if row.Status != "broken" || row.CheckedAt == nil || !row.CheckedAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("after revoking: %s, checked_at %v; want broken at the check time", row.Status, row.CheckedAt)
	}

	r.link(r.fake.Connect(0))
	if row = r.row(); row.Status != "active" {
		t.Fatalf("after linking a new pair: %s, want active", row.Status)
	}
}

func TestCheck_MissingScope_MarksBroken(t *testing.T) {
	r := newRig(t, nil)
	r.link(r.fake.WithoutScope(r.fake.Connect(0)))
	r.check()
	if row := r.row(); row.Status != "broken" {
		t.Fatalf("status %s, want broken", row.Status)
	}
}

func TestCheck_Outage_ChangesNothing(t *testing.T) {
	r := newRig(t, nil)
	r.link(r.fake.Connect(0))
	r.check()
	before := r.row()
	r.fake.SetUnavailable(true)
	r.clk.Advance(time.Hour)
	r.check()
	after := r.row()
	if after.Status != "active" || !after.CheckedAt.Equal(*before.CheckedAt) {
		t.Fatalf("after an outage: %s, checked_at %v; want active and %v", after.Status, after.CheckedAt, before.CheckedAt)
	}
}

func TestCheck_BrokenConnectionIsNotCheckedAgain(t *testing.T) {
	var calls int
	r := newRig(t, verifyFunc(func(context.Context, issuer.Connection) (issuer.IssuerAccount, error) {
		calls++
		return issuer.IssuerAccount{}, issuer.ErrBroken
	}))
	r.link(issuer.Connection{ClientID: "c", Secret: "fake-secret-for-the-test-only", AccountID: "a"})
	r.check()
	r.check()
	if calls != 1 {
		t.Fatalf("%d checks, want 1: a broken connection waits for a new pair", calls)
	}
}

// A new pair linked while a check of the old one is in flight must not be marked broken by the old pair's rejection.
func TestCheck_LinkedAgainMeanwhile_StaysActive(t *testing.T) {
	var r *rig
	r = newRig(t, verifyFunc(func(context.Context, issuer.Connection) (issuer.IssuerAccount, error) {
		r.link(issuer.Connection{ClientID: "c2", Secret: "another-fake-secret", AccountID: "a"})
		return issuer.IssuerAccount{}, issuer.ErrBroken
	}))
	r.link(issuer.Connection{ClientID: "c", Secret: "fake-secret-for-the-test-only", AccountID: "a"})
	r.check()
	row := r.row()
	if row.Status != "active" || row.ClientID != "c2" {
		t.Fatalf("status %s, client %s; want the new pair active", row.Status, row.ClientID)
	}
}

func TestCheck_PassesTheOpenedSecret(t *testing.T) {
	var got issuer.Connection
	r := newRig(t, verifyFunc(func(_ context.Context, c issuer.Connection) (issuer.IssuerAccount, error) {
		got = c
		return issuer.IssuerAccount{}, nil
	}))
	want := issuer.Connection{ClientID: "c", Secret: "fake-secret-for-the-test-only", AccountID: "a", BaseURL: "http://issuer.test"}
	r.link(want)
	r.check()
	if got != want {
		t.Fatalf("verified %s, want %s", got, want)
	}
}

func TestOpen_SealedForAnotherOwner_Fails(t *testing.T) {
	r := newRig(t, nil)
	row := r.link(r.fake.Connect(0))
	row.OwnerID = uuid.New()
	if _, err := connections.Open(r.secrets, row); err == nil {
		t.Fatal("a secret copied to another owner's row opened")
	}
	row = r.row()
	if _, err := connections.Open(r.secrets, row); err != nil {
		t.Fatal(err)
	}
}

func TestRun_ChecksAtStartAndStopsWithItsContext(t *testing.T) {
	r := newRig(t, nil)
	conn := r.fake.Connect(0)
	r.link(conn)
	r.fake.Revoke(conn)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.checker.Run(ctx); close(done) }()
	deadline := time.After(10 * time.Second)
	for r.row().Status != "broken" {
		select {
		case <-deadline:
			t.Fatal("the first check did not run at start")
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

type verifyFunc func(context.Context, issuer.Connection) (issuer.IssuerAccount, error)

func (f verifyFunc) Verify(ctx context.Context, c issuer.Connection) (issuer.IssuerAccount, error) {
	return f(ctx, c)
}
