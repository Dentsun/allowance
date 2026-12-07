//go:build e2e && testnet

package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/money"
)

// testnetValue reads a variable make smoke-testnet requires. It never logs the value.
func testnetValue(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("set %s", name)
	}
	return v
}

func callTool(t *testing.T, s *sdk.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s: %v, %v", name, res, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func walletAvailable(t *testing.T, s *sdk.ClientSession) int64 {
	t.Helper()
	var budget struct{ Wallet struct{ Available string } }
	callTool(t, s, "get_budget", nil, &budget)
	micros, err := money.Parse(budget.Wallet.Available)
	if err != nil {
		t.Fatalf("get_budget available %q: %v", budget.Wallet.Available, err)
	}
	return micros
}

// TestTestnet_AgentBuysOneNFT runs on a public testnet by hand (make smoke-testnet, ADR 0011): the agent pays Shop3
// for one NFT from its wallet, twice under one request ID, and pays once. The NFT's arrival and the on-chain
// balances are checked by hand.
func TestTestnet_AgentBuysOneNFT(t *testing.T) {
	key := testnetValue(t, "ALLOWANCE_TESTNET_AGENT_KEY")
	shop := strings.TrimRight(testnetValue(t, "ALLOWANCE_TESTNET_SHOP_URL"), "/")
	nft := testnetValue(t, "ALLOWANCE_TESTNET_NFT")

	s, err := connectMCP(key)
	if err != nil {
		t.Fatalf("connect with the agent key: %v", err)
	}
	defer func() { _ = s.Close() }()
	before := walletAvailable(t, s)

	// Fresh for each run: a fixed ID would replay the first run's purchase and pay nothing.
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	requestID := "testnet-" + hex.EncodeToString(suffix)
	args := map[string]any{"url": shop + "/v1/nfts/" + url.PathEscape(nft) + "/purchase", "method": "POST", "request_id": requestID}
	type payReply struct {
		Status     string
		PurchaseID string `json:"purchase_id"`
		Amount     string
		PaymentRef string `json:"payment_ref"`
	}
	var first, second payReply
	callTool(t, s, "pay_x402", args, &first)
	callTool(t, s, "pay_x402", args, &second)
	if first.Status != "approved" || first.PaymentRef == "" || second != first {
		t.Fatalf("first %+v, second %+v; want the same approved payment with a transaction hash twice", first, second)
	}
	paid, err := money.Parse(first.Amount)
	if err != nil {
		t.Fatalf("amount %q: %v", first.Amount, err)
	}
	// A public RPC may answer from a node a block behind the one that mined the payment, so the drop may show late.
	after := walletAvailable(t, s)
	for deadline := time.Now().Add(30 * time.Second); before-after < paid && time.Now().Before(deadline); after = walletAvailable(t, s) {
		time.Sleep(2 * time.Second)
	}
	if before-after != paid {
		t.Fatalf("available went from %s to %s, want down by %s once", money.Format(before), money.Format(after), first.Amount)
	}
	t.Logf("request_id %s, purchase %s, transaction %s", requestID, first.PurchaseID, first.PaymentRef)
}
