package drizzle_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/issuer/issuertest"
)

// The adapter runs the whole issuer suite against the fake served in Drizzle's shape, the same server the Compose
// gateway uses in make test-e2e-shop3. The hooks reach the in-process fake directly.
func TestDrizzle_PassesSuiteAgainstTheFake(t *testing.T) {
	issuertest.Run(t, func(t *testing.T) issuertest.Env {
		f := fake.New(clock.NewFake(now))
		srv := httptest.NewServer(f.Handler())
		t.Cleanup(srv.Close)
		conn := f.Connect(0)
		noScope := f.WithoutScope(conn)
		conn.BaseURL, noScope.BaseURL = srv.URL, srv.URL
		return issuertest.Env{
			Issuer:  drizzle.New(clock.NewFake(now)),
			Conn:    conn,
			NoScope: noScope,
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
