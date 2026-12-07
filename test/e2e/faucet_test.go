//go:build e2e && hosted && !shop3

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/secretscan"
)

// The local faucet pool of deploy/compose/compose.hosted.yml: Anvil's public account 9.
const (
	faucetPool     = "0xa0Ee7A142d267C1f36714E4a8F75612F20a79720"
	faucetDevKey   = "2a871d0798f97d79848a013d4936a73bf4cc922c825d33c1cf7073dff6d409c6" // gitleaks:allow
	faucetGrant    = int64(2_000_000)
	faucetDeadline = 120 * time.Second // the reconciler runs every 30 seconds
)

func balanceOf(t *testing.T, address string) int64 {
	t.Helper()
	got := uintWord(t, ethCall(t, selBalance+strings.Repeat("0", 24)+strings.ToLower(strings.TrimPrefix(address, "0x"))))
	if !got.IsInt64() {
		t.Fatalf("balance of %s does not fit int64", address)
	}
	return got.Int64()
}

// TestHosted_FaucetGrantLandsOnAgentWallet runs against make up COMPOSE_EXTRA=deploy/compose/compose.hosted.yml: a new
// agent's wallet receives one grant from the pool, and the pool key is nowhere in the gateway's log (ADR 0055).
func TestHosted_FaucetGrantLandsOnAgentWallet(t *testing.T) {
	if err := devchain.Mint(context.Background(), anvilURL(), devchain.LocalMockUSDC, faucetPool, 10*faucetGrant); err != nil {
		t.Fatal(err)
	}
	email := fmt.Sprintf("e2e-faucet-%d@example.com", time.Now().UnixNano())
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, map[string]string{"email": email, "password": e2ePassword}); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}
	token := login(t, email)
	rules := map[string]any{"per_purchase": "1.50", "daily": "5.00", "allowed_sellers": []string{"seller"}}
	status, body := send(t, http.MethodPost, "/v1/agents", token, "create-"+email, map[string]any{"name": "e2e faucet", "rules": rules})
	var agent agentReply
	if err := json.Unmarshal(body, &agent); status != http.StatusCreated || err != nil {
		t.Fatalf("create agent = %d %s", status, body)
	}

	deadline := time.Now().Add(faucetDeadline)
	for balanceOf(t, agent.WalletAddress) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if got := balanceOf(t, agent.WalletAddress); got != faucetGrant {
		t.Fatalf("the agent's wallet holds %d after %s, want one grant of %d", got, faucetDeadline, faucetGrant)
	}
	logs := gatewayLogs(t)
	if !strings.Contains(logs, "faucet on") {
		t.Fatal("the gateway did not log that the faucet is on: is compose.hosted.yml layered on?")
	}
	if found := secretscan.Scan([]secretscan.Source{{Name: "gateway log", Text: logs}}, []secretscan.Known{{Label: "faucet key", Value: faucetDevKey}}); len(found) != 0 {
		t.Fatalf("secrets in the gateway log: %v", found)
	}
}
