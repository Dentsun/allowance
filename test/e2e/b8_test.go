//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/scenario"
)

// runOutsideClient is a client the gateway knows nothing about, as Claude Desktop or Claude Code would be: it opens
// /mcp with the agent's key, starts a task, makes the scenario's tool calls and finishes the task. It has no model; the
// calls are the scenario's steps, so only the gateway's side of "same task, any brain" is under test.
func runOutsideClient(t *testing.T, agent agentReply, sc *scenario.Scenario) {
	t.Helper()
	s, err := connectMCP(agent.Key)
	if err != nil {
		t.Fatalf("connect with the agent key: %v", err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	call := func(tool string, args map[string]any) {
		res, err := s.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s = %v, %v", tool, res, err)
		}
	}
	call("start_task", map[string]any{"goal": "Buy the stamp NFTs the seller offers, then report."})
	for _, step := range sc.Steps {
		call(step.Tool, step.Args)
	}
	call("finish_task", map[string]any{"summary": "two bought, the third declined"})
}

// scriptedPurchases runs the file as the scripted runner does, with no task, and reads what the owner then sees.
func scriptedPurchases(t *testing.T, file string) []purchaseRow {
	t.Helper()
	email := fmt.Sprintf("e2e-scripted-%d@example.com", time.Now().UnixNano())
	runScenarioAs(t, file, email)
	token := login(t, email)
	status, body := send(t, http.MethodGet, "/v1/agents", token, "", nil)
	var agents []agentReply
	if err := json.Unmarshal(body, &agents); status != http.StatusOK || err != nil || len(agents) != 1 {
		t.Fatalf("list agents = %d %s", status, body)
	}
	return purchasesOf(t, token, agents[0].ID)
}

func TestScenario_B8_SameTaskSamePurchases(t *testing.T) {
	sc := loadScenario(t, "b8.yaml")

	scripted := scriptedPurchases(t, "b8.yaml")
	approved := 0
	for _, p := range scripted {
		if p.Status == "approved" {
			approved++
		}
	}
	if len(scripted) != 3 || approved != 2 {
		t.Fatalf("scripted purchases = %+v, want two approved and one declined", scripted)
	}

	_, token, agent := newFundedAgent(t, "b8-outside", sc.Agents[0])
	runOutsideClient(t, agent, sc)
	if got := purchasesOf(t, token, agent.ID); !slices.Equal(got, scripted) {
		t.Errorf("outside client purchases = %+v, want the scripted runner's %+v", got, scripted)
	}

	email, token, agent := newFundedAgent(t, "b8-llm", sc.Agents[0])
	task := runLLMTask(t, email, token, agent, sc, "two bought, the third declined")
	if task.Status != api.TaskStatusDone {
		t.Errorf("LLM task status = %s, want done", task.Status)
	}
	if got := purchasesOf(t, token, agent.ID); !slices.Equal(got, scripted) {
		t.Errorf("LLM runner purchases = %+v, want the scripted runner's %+v", got, scripted)
	}
}

func TestScenario_B8_OutsideClientCallsLoggedToItsTask(t *testing.T) {
	sc := loadScenario(t, "b8.yaml")
	_, token, agent := newFundedAgent(t, "b8-log", sc.Agents[0])
	runOutsideClient(t, agent, sc)

	status, body := send(t, http.MethodGet, "/v1/agents/"+agent.ID+"/tasks", token, "", nil)
	var tasks []api.Task
	if err := json.Unmarshal(body, &tasks); status != http.StatusOK || err != nil || len(tasks) != 1 {
		t.Fatalf("list tasks = %d %s, want the one task start_task opened", status, body)
	}
	task := tasks[0]
	// Every tool call but start_task is one step, finish_task included.
	if task.Brain != api.TaskBrainOutside || task.Status != api.TaskStatusDone || task.Summary == "" || int(task.Steps) != len(sc.Steps)+1 {
		t.Errorf("task = brain %s, status %s, steps %d, summary %q; want an outside task, done, %d steps and a summary", task.Brain, task.Status, task.Steps, task.Summary, len(sc.Steps)+1)
	}

	status, body = send(t, http.MethodGet, "/v1/agents/"+agent.ID+"/activity?limit=200", token, "", nil)
	var rows []api.Activity
	if err := json.Unmarshal(body, &rows); status != http.StatusOK || err != nil {
		t.Fatalf("list activity = %d %s", status, body)
	}
	if bytes.Contains(body, []byte(agent.Key)) {
		t.Error("the agent key is in the activity log")
	}
	var tools []string
	for _, row := range slices.Backward(rows) { // newest first from the API
		if row.Kind != api.ActivityKindToolCall {
			continue
		}
		tools = append(tools, row.Tool)
		if row.TaskId == nil || *row.TaskId != task.Id {
			t.Errorf("%s was logged against task %v, want %s", row.Tool, row.TaskId, task.Id)
		}
	}
	want := []string{"start_task", "pay_x402", "pay_x402", "pay_x402", "list_purchases", "finish_task"}
	if !slices.Equal(tools, want) {
		t.Errorf("logged calls = %v, want %v", tools, want)
	}
}
