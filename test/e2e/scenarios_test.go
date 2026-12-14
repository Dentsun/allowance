//go:build e2e

package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/scenario"
)

// runScenario runs one scenario file from scenarios/ against the running stack, as a fresh owner. The files are
// the ones `make demo` and the scripted runner use, so a passing test is also a passing demo.
func runScenario(t *testing.T, file string) { runScenarioAs(t, file, "") }

// runScenarioAs runs the scenario as the owner with that email, who may already exist (the runner signs up and
// then logs in, and a sign-up that finds the account is not an error). An empty email means a fresh owner.
func runScenarioAs(t *testing.T, file, email string) { runScenarioWith(t, file, email, nil) }

// runScenarioWith runs the scenario as runScenarioAs does, after setup has filled in the runner's optional parts
// (the shop and the issuer driver). A nil setup leaves them out.
func runScenarioWith(t *testing.T, file, email string, setup func(*scenario.Runner)) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", file)) //nolint:gosec // a fixed scenario name
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	rpc := devchain.LocalRPCURL
	if port := os.Getenv("ALLOWANCE_ANVIL_PORT"); port != "" {
		rpc = "http://127.0.0.1:" + port
	}
	if email == "" {
		email = "e2e-" + sc.Name + "-" + hex.EncodeToString(suffix) + "@example.com"
	}
	compose := scenario.ComposeFaults{File: filepath.Join("..", "..", "deploy", "compose", "compose.yml")}
	runner := scenario.Runner{ //nolint:gosec // test password
		Gateway: baseURL(), OwnerEmail: email, OwnerPassword: e2ePassword,
		RPCURL: rpc, Token: devchain.LocalMockUSDC,
		Faults: compose, Logs: compose, Out: testWriter{t},
	}
	if setup != nil {
		setup(&runner)
	}
	if err := runner.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
}

const e2ePassword = "an e2e test password" //nolint:gosec // test value

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) { w.t.Log(string(p)); return len(p), nil }

func TestB4_ThreeSuccessfulPaymentsThenInsufficientFunds(t *testing.T) { runScenario(t, "b4.yaml") }

func TestB5_EveryRuleDeclinesAndNothingIsPaid(t *testing.T) { runScenario(t, "b5.yaml") }

func TestB6_OneRequestIDPaysOnce(t *testing.T) { runScenario(t, "b6.yaml") }

func TestB9_OutagesAreToldApartAndSayWhetherToRetry(t *testing.T) { runScenario(t, "b9.yaml") }

// B25 waits out a confirmation: `make test-e2e` sets ALLOWANCE_CONFIRM_SECONDS to 60 for its stack, and the scenario
// waits for the reconciler's pass after it. A plain `make up` stack (900) does not pass it.
func TestB25_ConfirmationWaitsThenPaysRejectsAndExpires(t *testing.T) { runScenario(t, "b25.yaml") }

func TestB26_PurchaseEventsReachTheWebhookSigned(t *testing.T) { runScenario(t, "b26.yaml") }
