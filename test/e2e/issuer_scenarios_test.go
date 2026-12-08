//go:build e2e && shop3

package e2e_test

import (
	"os"
	"testing"

	"github.com/Dentsun/allowance/internal/scenario"
)

// shopURL is Shop3 as the host sees it; the gateway reaches the same shop as http://shop:8082 inside Compose.
const shopURL = "http://127.0.0.1:8082"

// devShopAdminKey is the admin key Shop3's Compose file sets for its ship and refund routes; ALLOWANCE_SHOP_ADMIN_KEY
// overrides it for a stack that sets another.
const devShopAdminKey = "dev-admin-key-not-a-secret-0000"

// runIssuerScenario runs a card scenario as a fresh owner, with Shop3 for its checkout sessions and the issuer driver
// of this build: the fake issuer's hooks for the gateway check, or a running Drizzle in make smoke (ADR 0007).
func runIssuerScenario(t *testing.T, file string) {
	t.Helper()
	runScenarioWith(t, file, "", func(r *scenario.Runner) {
		r.Shop, r.Issuer = shopURL, issuerDriver(t)
		if r.ShopAdminKey = os.Getenv("ALLOWANCE_SHOP_ADMIN_KEY"); r.ShopAdminKey == "" {
			r.ShopAdminKey = devShopAdminKey
		}
	})
}

func TestScenario_B10_LinkFundAndConnectTwoAgents(t *testing.T) { runIssuerScenario(t, "b10.yaml") }

func TestScenario_B11_CardPurchaseApproved(t *testing.T) { runIssuerScenario(t, "b11.yaml") }

func TestScenario_B12_InsufficientFundsOnTheCard(t *testing.T) { runIssuerScenario(t, "b12.yaml") }

func TestScenario_B13_IssuerSideRulesDecline(t *testing.T) { runIssuerScenario(t, "b13.yaml") }

func TestScenario_B14_PurchaseStaysApproved(t *testing.T) { runIssuerScenario(t, "b14.yaml") }

func TestScenario_B17_DisconnectReturnsTheAllocation(t *testing.T) { runIssuerScenario(t, "b17.yaml") }

func TestScenario_B18_OneTraceAcrossTheGatewayShopAndIssuer(t *testing.T) { runIssuerScenario(t, "b18.yaml") }

func TestScenario_B20_CardCheckoutWithoutIssuer(t *testing.T) { runIssuerScenario(t, "b20.yaml") }

func TestScenario_B21_RevokedPairThenNewPair(t *testing.T) { runIssuerScenario(t, "b21.yaml") }

func TestScenario_B16_BothBalancesGoodsByCardNFTByWallet(t *testing.T) {
	runIssuerScenario(t, "b16.yaml")
}

func TestScenario_B19_RefundedPurchaseIsMarkedAndReleased(t *testing.T) {
	runIssuerScenario(t, "b19.yaml")
}
