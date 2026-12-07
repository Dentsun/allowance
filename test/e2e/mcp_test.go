//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// connectMCP opens an MCP session on the running gateway with the agent key.
func connectMCP(key string) (*sdk.ClientSession, error) {
	transport := &sdk.StreamableClientTransport{Endpoint: baseURL() + "/mcp", HTTPClient: &http.Client{Transport: bearer{key}, Timeout: 30 * time.Second}, DisableStandaloneSSE: true}
	return sdk.NewClient(&sdk.Implementation{Name: "e2e", Version: "v0"}, nil).Connect(context.Background(), transport, nil)
}

func TestMCP_AgentKeyListsToolsAndReadsItsBudget(t *testing.T) {
	email := fmt.Sprintf("e2e-mcp-%d@example.com", time.Now().UnixNano())
	creds := map[string]string{"email": email, "password": "an e2e test password"} //nolint:gosec // test value
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, creds); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}
	status, body := send(t, http.MethodPost, "/v1/sessions", "", "", creds)
	var session struct{ Token string }
	if err := json.Unmarshal(body, &session); status != http.StatusOK || err != nil {
		t.Fatalf("login = %d %s", status, body)
	}
	create := map[string]any{"name": "e2e mcp agent", "rules": map[string]any{"per_purchase": "1.50", "daily": "10", "allowed_sellers": []string{"seller.example"}}}
	status, body = send(t, http.MethodPost, "/v1/agents", session.Token, "create-"+email, create)
	var agent agentReply
	if err := json.Unmarshal(body, &agent); status != http.StatusCreated || err != nil {
		t.Fatalf("create agent = %d %s", status, body)
	}

	if s, err := connectMCP("alw_" + strings.Repeat("0", 43)); err == nil {
		_ = s.Close()
		t.Fatal("a made-up key connected")
	}

	s, err := connectMCP(agent.Key)
	if err != nil {
		t.Fatalf("connect with the agent key: %v", err)
	}
	defer func() { _ = s.Close() }()
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"finish_task", "get_budget", "list_purchases", "pay_checkout", "pay_x402", "start_task"}) {
		t.Fatalf("tools = %v", names)
	}

	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: "get_budget"})
	if err != nil || res.IsError {
		t.Fatalf("get_budget = %v, %v", res, err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var got struct {
		Wallet struct{ Address, Available, Reserved, Currency string }
		Card   struct{ Connected bool }
		Rules  struct {
			PerPurchase    string   `json:"per_purchase"`
			AllowedSellers []string `json:"allowed_sellers"`
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Wallet.Address != agent.WalletAddress || got.Wallet.Available != "0.00" || got.Wallet.Reserved != "0.00" || got.Wallet.Currency != "USDC" ||
		got.Card.Connected || got.Rules.PerPurchase != "1.50" || !slices.Equal(got.Rules.AllowedSellers, []string{"seller.example"}) {
		t.Errorf("get_budget = %s", raw)
	}
	if strings.Contains(string(raw), agent.Key) {
		t.Error("the agent key is in a tool result")
	}

	// Closing the agent stops its key at once.
	if status, body := send(t, http.MethodDelete, "/v1/agents/"+agent.ID, session.Token, "close-"+email, nil); status != http.StatusOK {
		t.Fatalf("close = %d %s", status, body)
	}
	if _, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: "get_budget"}); err == nil {
		t.Error("a closed agent's key still worked")
	}
}
