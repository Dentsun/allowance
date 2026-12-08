//go:build e2e && hosted && !shop3

package e2e_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/scenario"
)

// fundFaucetPool gives the local pool tokens to send, the one thing the operator would do on a real chain. The agents
// are never minted to: the demo's money comes from the pool alone.
func fundFaucetPool(t *testing.T) {
	t.Helper()
	if err := devchain.Mint(context.Background(), anvilURL(), devchain.LocalMockUSDC, faucetPool, 10*faucetGrant); err != nil {
		t.Fatal(err)
	}
}

// TestScenario_Demo_HostedFaucetFunds runs scenarios/demo.yaml against make up COMPOSE_EXTRA=deploy/compose/compose.hosted.yml.
// The runner is told it is hosted, so it would refuse a fund line: the 2.00 the first get_budget expects can only
// have come from the faucet.
func TestScenario_Demo_HostedFaucetFunds(t *testing.T) {
	fundFaucetPool(t)
	runScenarioWith(t, "demo.yaml", "", func(r *scenario.Runner) { r.Hosted = true })
}

// TestScenario_Demo_NoModelKeyNeeded runs the real script runner as a process whose environment has no model key, against
// the hosted gateway by ALLOWANCE_GATEWAY_URL. The gateway would not have started with a key set, so neither side has one.
func TestScenario_Demo_NoModelKeyNeeded(t *testing.T) {
	fundFaucetPool(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ALLOWANCE_MODEL_API_KEY=") && !strings.HasPrefix(kv, "ALLOWANCE_HOSTED=") && !strings.HasPrefix(kv, "ALLOWANCE_GATEWAY_URL=") {
			env = append(env, kv)
		}
	}
	env = append(env, "ALLOWANCE_HOSTED=true", "ALLOWANCE_GATEWAY_URL="+baseURL())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/runner", "--brain=script", "--scenario="+filepath.Join(root, "scenarios", "demo.yaml")) //nolint:gosec // fixed arguments
	cmd.Dir, cmd.Env = root, env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "ALLOWANCE_MODEL_API_KEY") {
			t.Fatalf("the runner's environment has a model key variable: %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("runner: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "step 5: list_purchases") {
		t.Fatalf("the runner did not finish the demo:\n%s", out.String())
	}
}
