//go:build e2e

package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"testing"
	"time"
)

type agentReply struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	WalletAddress string `json:"wallet_address"`
	Key           string `json:"key"`
}

func TestAgentCreateRotateAndClose(t *testing.T) {
	email := fmt.Sprintf("e2e-agent-%d@example.com", time.Now().UnixNano())
	creds := map[string]string{"email": email, "password": "an e2e test password"} //nolint:gosec // test value
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, creds); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}
	status, body := send(t, http.MethodPost, "/v1/sessions", "", "", creds)
	var session struct{ Token string }
	if err := json.Unmarshal(body, &session); status != http.StatusOK || err != nil {
		t.Fatalf("login = %d %s", status, body)
	}

	create := map[string]any{"name": "e2e agent", "rules": map[string]any{"per_purchase": "1.50", "daily": "10", "allowed_sellers": []string{"seller.example"}}}
	key := "create-" + email
	status, first := send(t, http.MethodPost, "/v1/agents", session.Token, key, create)
	var agent agentReply
	if err := json.Unmarshal(first, &agent); status != http.StatusCreated || err != nil {
		t.Fatalf("create agent = %d %s", status, first)
	}
	if !regexp.MustCompile(`^alw_[0-9A-Za-z]{43}$`).MatchString(agent.Key) || !regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`).MatchString(agent.WalletAddress) {
		t.Fatalf("key or address has the wrong shape: %s", first)
	}
	if status, second := send(t, http.MethodPost, "/v1/agents", session.Token, key, create); status != http.StatusCreated || !bytes.Equal(first, second) {
		t.Fatalf("repeated create = %d %s, want the first reply", status, second)
	}

	status, body = send(t, http.MethodGet, "/v1/agents/"+agent.ID, session.Token, "", nil)
	if status != http.StatusOK || bytes.Contains(body, []byte(agent.Key)) {
		t.Fatalf("GET agent = %d, the key must not be shown again: %s", status, body)
	}

	status, body = send(t, http.MethodPost, "/v1/agents/"+agent.ID+"/key", session.Token, "rotate-"+email, nil)
	var rotated agentReply
	if err := json.Unmarshal(body, &rotated); status != http.StatusOK || err != nil || rotated.Key == "" || rotated.Key == agent.Key {
		t.Fatalf("rotate = %d %s", status, body)
	}

	status, body = send(t, http.MethodDelete, "/v1/agents/"+agent.ID, session.Token, "close-"+email, nil)
	var closed agentReply
	if err := json.Unmarshal(body, &closed); status != http.StatusOK || err != nil || closed.Status != "closed" {
		t.Fatalf("close = %d %s", status, body)
	}
}
