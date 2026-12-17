//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/brain"
	"github.com/Dentsun/allowance/internal/brain/fake"
	"github.com/Dentsun/allowance/internal/scenario"
)

// TestB29_RunnerWaitsForTheOwnersConfirmation runs a task on an agent that confirms every purchase through the LLM
// brain's real loop with the fake model. The owner confirms through the owner API while the runner waits, and the
// model's next turn sees the paid result: two model turns, where calling again from the model would need three
// (ADR 0104).
func TestB29_RunnerWaitsForTheOwnersConfirmation(t *testing.T) {
	email, token, agent := newFundedAgent(t, "b29", scenario.Agent{
		Rules: scenario.Rules{PerPurchase: "1.50", Daily: "10.00", AllowedSellers: []string{"seller"}, Confirm: "always"},
		Fund:  "5.00",
	})
	status, body := send(t, http.MethodPost, "/v1/agents/"+agent.ID+"/tasks", token, "task-"+email, map[string]any{"prompt": "Buy the stamp NFT, then report.", "brain": "llm"})
	var queued api.Task
	if err := json.Unmarshal(body, &queued); status != http.StatusCreated || err != nil {
		t.Fatalf("queue task = %d %s", status, body)
	}
	m := fake.New(
		fake.Turn{
			Calls: []brain.ToolCall{fake.Call("call-pay", brain.GatewayServer+"__pay_x402", map[string]any{"url": "http://seller:8080/nft/1", "request_id": "b29-1"})},
			Usage: brain.Usage{InputTokens: 1000, OutputTokens: 100},
		},
		fake.Turn{
			Calls: []brain.ToolCall{fake.Call("call-finish", brain.GatewayServer+"__finish_task", map[string]any{"summary": "bought the NFT after my owner confirmed"})},
			Usage: brain.Usage{InputTokens: 2000, OutputTokens: 50},
		},
	)
	price, err := brain.PriceOf(brain.DefaultModel)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	confirmed := make(chan error, 1)
	go func() {
		err := confirmWhenWaiting(ctx, token, agent.ID)
		if err != nil {
			cancel() // the runner would otherwise wait out the task
		}
		confirmed <- err
	}()
	runErr := brain.Run(ctx, brain.Config{Gateway: baseURL(), Key: brain.Secret(agent.Key), Model: m, Price: price, Out: testWriter{t}})
	if err := <-confirmed; err != nil {
		t.Fatalf("the owner's confirm: %v", err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}

	if len(m.Histories) != 2 {
		t.Fatalf("%d model turns, want 2: the runner waits without a turn", len(m.Histories))
	}
	h := m.Histories[1]
	if res := h[len(h)-1].Results; len(res) != 1 || !strings.Contains(res[0].Text, `"status":"approved"`) {
		t.Errorf("the model's second turn saw %+v, want the approved result", res)
	}
	status, body = send(t, http.MethodGet, "/v1/agents/"+agent.ID+"/tasks/"+queued.Id.String(), token, "", nil)
	var task api.Task
	if err := json.Unmarshal(body, &task); status != http.StatusOK || err != nil {
		t.Fatalf("read task = %d %s", status, body)
	}
	// Steps are tool calls: the pay call, the runner's one repeat and finish_task. The reads took none.
	if task.Status != api.TaskStatusDone || task.Steps != 3 {
		t.Errorf("task = status %s, steps %d; want done and 3", task.Status, task.Steps)
	}
	if got := purchasesOf(t, token, agent.ID); len(got) != 1 || got[0].Status != "approved" || got[0].Amount != "1.50" {
		t.Errorf("purchases = %+v, want one approved for 1.50", got)
	}
}

// confirmWhenWaiting confirms the agent's first purchase that waits for its owner, as the owner would on the page.
func confirmWhenWaiting(ctx context.Context, token, agentID string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		status, body, err := sendCtx(ctx, http.MethodGet, "/v1/agents/"+agentID+"/purchases", token, "", nil)
		if err != nil {
			return err
		}
		var rows []struct{ Id, Status string }
		if err := json.Unmarshal(body, &rows); status != http.StatusOK || err != nil {
			return fmt.Errorf("list purchases = %d %s", status, body)
		}
		for _, p := range rows {
			if p.Status == "awaiting_confirmation" {
				status, body, err := sendCtx(ctx, http.MethodPost, "/v1/purchases/"+p.Id+"/confirm", token, uuid.NewString(), nil)
				if err == nil && status != http.StatusAccepted {
					err = fmt.Errorf("confirm = %d %s", status, body)
				}
				return err
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("no purchase waited for the owner within a minute")
		case <-time.After(250 * time.Millisecond):
		}
	}
}
