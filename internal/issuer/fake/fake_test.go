package fake_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/issuer/issuertest"
)

var now = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func TestFake_PassesSuite(t *testing.T) {
	issuertest.Run(t, func(t *testing.T) issuertest.Env {
		f := fake.New(clock.NewFake(now))
		conn := f.Connect(0)
		return issuertest.Env{
			Issuer:  f,
			Conn:    conn,
			NoScope: f.WithoutScope(conn),
			Fund:    func(micros int64) { f.Fund(conn, micros) },
			Revoke:  func() { f.Revoke(conn) },
			Outage:  func() { f.SetUnavailable(true) },
			Limits: func(_ *testing.T, id string) (int64, int64, *time.Time) {
				l := f.Limits(id)
				return l.PerTxnMinor, l.DailyMinor, l.ExpiresAt
			},
		}
	})
}

func TestFake_SyncRulesStoresFlooredCents(t *testing.T) {
	f := fake.New(clock.NewFake(now))
	conn := f.Connect(0)
	a, err := f.Onboard(context.Background(), conn, issuer.AgentSpec{ID: "ref-1", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	expiry := now.Add(time.Hour)
	if err := f.SyncRules(context.Background(), conn, a.ID, issuer.Rules{PerPurchaseCapMicros: 1_234_567, DailyLimitMicros: 5_000, ExpiresAt: &expiry}); err != nil {
		t.Fatal(err)
	}
	got := f.Limits(a.ID)
	if got.PerTxnMinor != 123 || got.DailyMinor != 1 || got.ExpiresAt == nil || !got.ExpiresAt.Equal(expiry) {
		t.Errorf("Limits = %+v, want 123 cents, 1 cent and the expiry", got)
	}
	if err := f.SyncRules(context.Background(), conn, a.ID, issuer.Rules{PerPurchaseCapMicros: 20_000, DailyLimitMicros: 30_000}); err != nil {
		t.Fatal(err)
	}
	got = f.Limits(a.ID)
	if got.PerTxnMinor != 2 || got.DailyMinor != 3 || got.ExpiresAt == nil || !got.ExpiresAt.Equal(expiry) {
		t.Errorf("Limits after a sync without expiry = %+v, want 2 cents, 3 cents and the earlier expiry kept", got)
	}
}

func TestFake_SetOutcomeSwitchesTheCard_B13(t *testing.T) {
	f := fake.New(clock.NewFake(now))
	conn := f.Connect(0)
	ctx := context.Background()

	first, err := f.Onboard(ctx, conn, issuer.AgentSpec{ID: "ref-1", Name: "A"})
	if err != nil || first.Card.Number != fake.CardApproved {
		t.Fatalf("default card = %v, %v; want the approving card", first.Card, err)
	}
	f.SetOutcome(first.ID, fake.OutcomeInsufficientFunds)
	card, err := f.ReplaceCard(ctx, conn, first.ID)
	if err != nil || card.Number != fake.CardInsufficientFunds || card.Last4 != "0010" {
		t.Fatalf("card after SetOutcome = %v, %v; want the code 51 card", card, err)
	}

	f.SetDefaultOutcome(fake.OutcomeTimeout)
	second, err := f.Onboard(ctx, conn, issuer.AgentSpec{ID: "ref-2", Name: "B"})
	if err != nil || second.Card.Number != fake.CardTimeout {
		t.Fatalf("card for a new agent = %v, %v; want the timeout card", second.Card, err)
	}
}

func TestFake_AnotherOwnersAgentIsNotFound_P6(t *testing.T) {
	f := fake.New(clock.NewFake(now))
	mine, theirs := f.Connect(0), f.Connect(0)
	a, err := f.Onboard(context.Background(), mine, issuer.AgentSpec{ID: "ref-1", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Balance(context.Background(), theirs, a.ID); !errors.Is(err, issuer.ErrNotFound) {
		t.Errorf("another owner's Balance error = %v, want ErrNotFound", err)
	}
}

func TestFake_CardConstantsPinned(t *testing.T) {
	want := map[string]string{
		fake.CardApproved:          "4000000000000002",
		fake.CardInsufficientFunds: "4000000000000010",
		fake.CardOverLimit:         "4000000000000028",
		fake.CardNotPermitted:      "4000000000000036",
		fake.CardRestricted:        "4000000000000044",
		fake.CardTimeout:           "4000000000000051",
	}
	for got, w := range want {
		if got != w {
			t.Errorf("card %s, want %s", got, w)
		}
	}
}
