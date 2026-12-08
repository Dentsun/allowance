//go:build e2e

package e2e_test

import (
	"testing"

	"github.com/Dentsun/allowance/internal/api"
)

// TestLLM_FakeModel_CompletesB4Task runs B4's task through the LLM brain's real loop (claim, MCP, cost reports)
// with the fake model: the model's tool calls are the steps of scenarios/b4.yaml, so the file stays the one source.
// No key is involved; the real provider is run by hand only (ADR 0042).
func TestLLM_FakeModel_CompletesB4Task(t *testing.T) {
	sc := loadScenario(t, "b4.yaml")
	email, token, agent := newFundedAgent(t, "llm", sc.Agents[0])

	task := runLLMTask(t, email, token, agent, sc, "three bought, the fourth declined")
	if task.Status != api.TaskStatusDone || task.Cost == "0.00" || task.Summary == "" || int(task.Steps) != len(sc.Steps)+1 {
		t.Errorf("task = status %s, cost %s, steps %d, summary %q; want done, a cost above zero, %d steps and a summary", task.Status, task.Cost, task.Steps, task.Summary, len(sc.Steps)+1)
	}
	purchases := purchasesOf(t, token, agent.ID)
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
