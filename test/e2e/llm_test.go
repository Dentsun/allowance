//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/brain"
	"github.com/Dentsun/allowance/internal/brain/fake"
	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/scenario"
)

// TestLLM_FakeModel_CompletesB4Task runs B4's task through the LLM brain's real loop (claim, MCP, cost reports)
// with the fake model: the model's tool calls are the steps of scenarios/b4.yaml, so the file stays the one source.
// No key is involved; the real provider is run by hand only (ADR 0042). It calls brain.Run directly because the
// runner's --brain=llm entry point refuses when CI is set, by design.
func TestLLM_FakeModel_CompletesB4Task(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", "b4.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	buyer := sc.Agents[0]

	email := fmt.Sprintf("e2e-llm-%d@example.com", time.Now().UnixNano())
	creds := map[string]string{"email": email, "password": e2ePassword}
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, creds); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}
	status, body := send(t, http.MethodPost, "/v1/sessions", "", "", creds)
	var session struct{ Token string }
	if err := json.Unmarshal(body, &session); status != http.StatusOK || err != nil {
		t.Fatalf("login = %d %s", status, body)
	}
	rules := map[string]any{"per_purchase": buyer.Rules.PerPurchase, "daily": buyer.Rules.Daily, "allowed_sellers": buyer.Rules.AllowedSellers}
	status, body = send(t, http.MethodPost, "/v1/agents", session.Token, "create-"+email, map[string]any{"name": "e2e llm buyer", "rules": rules})
	var agent agentReply
	if err := json.Unmarshal(body, &agent); status != http.StatusCreated || err != nil {
		t.Fatalf("create agent = %d %s", status, body)
	}
	rpc := devchain.LocalRPCURL
	if port := os.Getenv("ALLOWANCE_ANVIL_PORT"); port != "" {
		rpc = "http://127.0.0.1:" + port
	}
	fund, err := money.Parse(buyer.Fund)
	if err != nil {
		t.Fatal(err)
	}
	if err := devchain.Mint(context.Background(), rpc, devchain.LocalMockUSDC, agent.WalletAddress, fund); err != nil {
		t.Fatal(err)
	}
	status, body = send(t, http.MethodPost, "/v1/agents/"+agent.ID+"/tasks", session.Token, "task-"+email, map[string]any{"prompt": "Buy the stamp NFTs the seller offers, then report.", "brain": "llm"})
	var queued api.Task
	if err := json.Unmarshal(body, &queued); status != http.StatusCreated || err != nil {
		t.Fatalf("queue task = %d %s", status, body)
	}

	var turns []fake.Turn
	for i, step := range sc.Steps {
		turns = append(turns, fake.Turn{
			Calls: []brain.ToolCall{fake.Call(fmt.Sprintf("call-%d", i), brain.GatewayServer+"__"+step.Tool, step.Args)},
			Usage: brain.Usage{InputTokens: 1000, OutputTokens: 100},
		})
	}
	turns = append(turns, fake.Turn{
		Calls: []brain.ToolCall{fake.Call("call-last", brain.GatewayServer+"__finish_task", map[string]any{"summary": "three bought, the fourth declined"})},
		Usage: brain.Usage{InputTokens: 2000, OutputTokens: 50},
	})
	price, err := brain.PriceOf(brain.DefaultModel)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := brain.Run(ctx, brain.Config{Gateway: baseURL(), Key: brain.Secret(agent.Key), Model: fake.New(turns...), Price: price, Out: testWriter{t}}); err != nil {
		t.Fatal(err)
	}

	status, body = send(t, http.MethodGet, "/v1/agents/"+agent.ID+"/tasks/"+queued.Id.String(), session.Token, "", nil)
	var task api.Task
	if err := json.Unmarshal(body, &task); status != http.StatusOK || err != nil {
		t.Fatalf("read task = %d %s", status, body)
	}
	if task.Status != api.Done || task.Cost == "0.00" || task.Summary == "" || int(task.Steps) != len(sc.Steps)+1 {
		t.Errorf("task = status %s, cost %s, steps %d, summary %q; want done, a cost above zero, %d steps and a summary", task.Status, task.Cost, task.Steps, task.Summary, len(sc.Steps)+1)
	}
	status, body = send(t, http.MethodGet, "/v1/agents/"+agent.ID+"/purchases", session.Token, "", nil)
	var purchases []struct{ Status, Reason string }
	if err := json.Unmarshal(body, &purchases); status != http.StatusOK || err != nil {
		t.Fatalf("list purchases = %d %s", status, body)
	}
	approved, declined := 0, 0
	for _, p := range purchases {
		switch p.Status {
		case "approved":
			approved++
		case "declined":
			declined++
			if p.Reason != "insufficient_funds" {
				t.Errorf("declined for %q, want insufficient_funds", p.Reason)
			}
		}
	}
	if approved != 3 || declined != 1 || len(purchases) != 4 {
		t.Errorf("purchases = %+v, want three approved and one declined for insufficient_funds, as in B4", purchases)
	}
}
