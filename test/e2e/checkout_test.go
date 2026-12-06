//go:build e2e && shop3

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// shopURL is Shop3 as the host sees it; the gateway reaches the same shop as http://shop:8082 inside Compose.
const shopURL = "http://127.0.0.1:8082"

// newShopSession opens a checkout session at Shop3 over its REST routes and returns its ID.
func newShopSession(t *testing.T) string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, shopURL+"/checkout_sessions",
		bytes.NewReader([]byte(`{"line_items":[{"id":"tee-black-m"}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("API-Version", "2026-04-17")
	req.Header.Set("Idempotency-Key", fmt.Sprintf("e2e-b20-%d", time.Now().UnixNano()))
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) //nolint:gosec // a fixed local address
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var session struct{ ID string }
	if err := json.Unmarshal(body, &session); resp.StatusCode != http.StatusCreated || err != nil || session.ID == "" {
		t.Fatalf("create session = %d %s", resp.StatusCode, body)
	}
	return session.ID
}

// B20: an agent its owner never connected to a card issuer pays a real Shop3 session. The answer is no funding source,
// not retryable, and nothing is recorded.
func TestScenario_B20_CardCheckoutWithoutIssuer(t *testing.T) {
	email := fmt.Sprintf("e2e-b20-%d@example.com", time.Now().UnixNano())
	creds := map[string]string{"email": email, "password": e2ePassword}
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, creds); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}
	status, body := send(t, http.MethodPost, "/v1/sessions", "", "", creds)
	var session struct{ Token string }
	if err := json.Unmarshal(body, &session); status != http.StatusOK || err != nil {
		t.Fatalf("login = %d %s", status, body)
	}
	create := map[string]any{"name": "e2e b20 agent", "rules": map[string]any{"per_purchase": "100", "daily": "500", "allowed_sellers": []string{"shop"}}}
	status, body = send(t, http.MethodPost, "/v1/agents", session.Token, "create-"+email, create)
	var agent agentReply
	if err := json.Unmarshal(body, &agent); status != http.StatusCreated || err != nil {
		t.Fatalf("create agent = %d %s", status, body)
	}

	s, err := connectMCP(agent.Key)
	if err != nil {
		t.Fatalf("connect with the agent key: %v", err)
	}
	defer func() { _ = s.Close() }()
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: "pay_checkout", Arguments: map[string]any{
		"shop_url": "http://shop:8082", "checkout_session_id": newShopSession(t),
	}})
	if err != nil || res.IsError {
		t.Fatalf("pay_checkout = %v, %v", res, err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var got struct {
		Status     string
		Reason     string
		Retryable  *bool
		PurchaseID string `json:"purchase_id"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "declined" || got.Reason != "no_funding_source" || got.Retryable == nil || *got.Retryable || got.PurchaseID != "" {
		t.Fatalf("pay_checkout = %s", raw)
	}

	list, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_purchases"})
	if err != nil || list.IsError {
		t.Fatalf("list_purchases = %v, %v", list, err)
	}
	raw, _ = json.Marshal(list.StructuredContent)
	var purchases struct{ Purchases []json.RawMessage }
	if err := json.Unmarshal(raw, &purchases); err != nil || len(purchases.Purchases) != 0 {
		t.Fatalf("list_purchases = %s, want none", raw)
	}
}
