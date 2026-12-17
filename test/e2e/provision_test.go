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

// loadScenario parses one file from scenarios/.
func loadScenario(t *testing.T, file string) *scenario.Scenario {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", file)) //nolint:gosec // a fixed scenario name
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// login logs in as an owner that exists and returns its session token.
func login(t *testing.T, email string) string {
	t.Helper()
	status, body := send(t, http.MethodPost, "/v1/sessions", "", "", map[string]string{"email": email, "password": e2ePassword})
	var session struct{ Token string }
	if err := json.Unmarshal(body, &session); status != http.StatusOK || err != nil {
		t.Fatalf("login = %d %s", status, body)
	}
	return session.Token
}

// newFundedAgent signs a fresh owner up, creates the scenario agent a for it with the scenario's rules, and mints its
// fund on the local chain. It is what the scripted runner does for an agent, for brains that do not use the runner.
func newFundedAgent(t *testing.T, label string, a scenario.Agent) (email, token string, agent agentReply) {
	t.Helper()
	email = fmt.Sprintf("e2e-%s-%d@example.com", label, time.Now().UnixNano())
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, map[string]string{"email": email, "password": e2ePassword}); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}
	token = login(t, email)
	rules := map[string]any{"per_purchase": a.Rules.PerPurchase, "daily": a.Rules.Daily, "allowed_sellers": a.Rules.AllowedSellers}
	if a.Rules.Confirm != "" {
		rules["confirm"] = a.Rules.Confirm
	}
	status, body := send(t, http.MethodPost, "/v1/agents", token, "create-"+email, map[string]any{"name": "e2e " + label + " buyer", "rules": rules})
	if err := json.Unmarshal(body, &agent); status != http.StatusCreated || err != nil {
		t.Fatalf("create agent = %d %s", status, body)
	}
	rpc := devchain.LocalRPCURL
	if port := os.Getenv("ALLOWANCE_ANVIL_PORT"); port != "" {
		rpc = "http://127.0.0.1:" + port
	}
	fund, err := money.Parse(a.Fund)
	if err != nil {
		t.Fatal(err)
	}
	if err := devchain.Mint(context.Background(), rpc, devchain.LocalMockUSDC, agent.WalletAddress, fund); err != nil {
		t.Fatal(err)
	}
	return email, token, agent
}

// runLLMTask queues a task for the agent, drives it through the LLM brain's real loop with the fake model, and returns
// the task as the gateway then shows it. The model's tool calls are the scenario's steps, then finish_task. It calls
// brain.Run directly because the runner's --brain=llm entry point refuses when CI is set, by design.
func runLLMTask(t *testing.T, email, token string, agent agentReply, sc *scenario.Scenario, summary string) api.Task {
	t.Helper()
	status, body := send(t, http.MethodPost, "/v1/agents/"+agent.ID+"/tasks", token, "task-"+email, map[string]any{"prompt": "Buy the stamp NFTs the seller offers, then report.", "brain": "llm"})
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
		Calls: []brain.ToolCall{fake.Call("call-last", brain.GatewayServer+"__finish_task", map[string]any{"summary": summary})},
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
	status, body = send(t, http.MethodGet, "/v1/agents/"+agent.ID+"/tasks/"+queued.Id.String(), token, "", nil)
	var task api.Task
	if err := json.Unmarshal(body, &task); status != http.StatusOK || err != nil {
		t.Fatalf("read task = %d %s", status, body)
	}
	return task
}

// purchaseRow is the part of a purchase that does not depend on which brain made it: no ID, hash or time.
type purchaseRow struct{ Status, Reason, Rule, Rail, Source, Amount, Currency string }

// purchasesOf lists the agent's purchases as the owner sees them, newest first.
func purchasesOf(t *testing.T, token, agentID string) []purchaseRow {
	t.Helper()
	status, body := send(t, http.MethodGet, "/v1/agents/"+agentID+"/purchases", token, "", nil)
	var rows []purchaseRow
	if err := json.Unmarshal(body, &rows); status != http.StatusOK || err != nil {
		t.Fatalf("list purchases = %d %s", status, body)
	}
	return rows
}
