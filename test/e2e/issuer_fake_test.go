//go:build e2e && shop3 && !smoke

package e2e_test

import (
	"os"
	"testing"

	"github.com/Dentsun/allowance/internal/scenario"
)

// issuerDriver is the fake issuer the Compose gateway uses in make test-e2e-shop3 (compose.fake-issuer.yml).
func issuerDriver(*testing.T) scenario.IssuerDriver {
	port := os.Getenv("ALLOWANCE_FAKE_ISSUER_PORT")
	if port == "" {
		port = "8095"
	}
	return scenario.FakeIssuer{URL: "http://127.0.0.1:" + port}
}
