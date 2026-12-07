//go:build e2e && shop3 && smoke

package e2e_test

import (
	"os"
	"testing"

	"github.com/Dentsun/allowance/internal/scenario"
)

// issuerDriver is the running Drizzle that make smoke brings up next to the gateway.
func issuerDriver(t *testing.T) scenario.IssuerDriver {
	t.Helper()
	accounts, ctl := os.Getenv("ALLOWANCE_DRIZZLE_URL"), os.Getenv("DRIZZLECTL")
	if accounts == "" || ctl == "" {
		t.Fatal("ALLOWANCE_DRIZZLE_URL and DRIZZLECTL must be set: run make smoke")
	}
	tempo := os.Getenv("ALLOWANCE_TEMPO_URL")
	if tempo == "" {
		tempo = "http://127.0.0.1:3200"
	}
	return scenario.DrizzleIssuer{AccountsURL: accounts, MetricsURL: "http://127.0.0.1:9102/metrics", Drizzlectl: ctl, TempoURL: tempo}
}
