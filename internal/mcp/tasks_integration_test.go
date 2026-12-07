//go:build integration

package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/tasks"
)

// ownerTask queues a task for the agent the way the owner API does.
func (r *rig) ownerTask(a db.Agent, maxSteps int32) db.Task {
	r.t.Helper()
	l := r.tasks.Defaults()
	l.Steps = maxSteps
	t, err := r.tasks.Create(context.Background(), r.q, a.ID, "buy one thing", tasks.BrainOutside, l)
	if err != nil {
		r.t.Fatal(err)
	}
	return t
}

func (r *rig) taskRow(id uuid.UUID) db.Task {
	r.t.Helper()
	var t db.Task
	err := r.pool.QueryRow(context.Background(), `select id, status, steps, summary from tasks where id = $1`, id).Scan(&t.ID, &t.Status, &t.Steps, &t.Summary)
	if err != nil {
		r.t.Fatal(err)
	}
	return t
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func mustOK(t *testing.T, res *sdk.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", text(res))
	}
	return structured(t, res.StructuredContent)
}

func mustRefuse(t *testing.T, res *sdk.CallToolResult, want string) {
	t.Helper()
	if !res.IsError || text(res) != want {
		t.Fatalf("result = %v %q, want the refusal %q", res.IsError, text(res), want)
	}
}

func TestTask_StepLimit_LimitReached_LaterCallsFailPlainly(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{any: true})
	task := r.ownerTask(a, 2)
	url, hits := sellerAsking402(t)
	s := connect(t, r.srv.URL, key)
	mustOK(t, call(t, s, "get_budget", nil))
	mustOK(t, call(t, s, "get_budget", nil))
	mustRefuse(t, call(t, s, "get_budget", nil), msgTaskLimit)
	if got := r.taskRow(task.ID); got.Status != tasks.StatusLimitReached || got.Steps != 2 {
		t.Fatalf("task = %s with %d steps, want limit_reached with 2", got.Status, got.Steps)
	}
	mustRefuse(t, call(t, s, "pay_x402", map[string]any{"url": url, "request_id": "late"}), msgTaskLimit)
	if hits() != 0 || purchaseCount(t, r, a) != 0 {
		t.Fatal("the pay flow ran after the limit")
	}
	if n := r.count(`select count(*) from activity where task_id = $1 and kind = 'tool_call'`, task.ID); n != 4 {
		t.Fatalf("%d tool_call rows on the task, want 4 (refusals too)", n)
	}
}

func TestTask_ConcurrentCallsAtStepLimit_NeverExceeds(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{any: true})
	task := r.ownerTask(a, 5)
	const callers = 20
	results := make([]*sdk.CallToolResult, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			<-start
			results[i], errs[i] = callOnce(r.srv.URL, key, "get_budget", nil)
		})
	}
	close(start)
	wg.Wait()
	passed, refused := 0, 0
	for i, res := range results {
		switch {
		case errs[i] != nil:
			t.Errorf("call %d: %v", i, errs[i])
		case !res.IsError:
			passed++
		case text(res) == msgTaskLimit:
			refused++
		default:
			t.Errorf("call %d: %q", i, text(res))
		}
	}
	if passed != 5 || refused != 15 {
		t.Fatalf("%d passed and %d refused, want 5 and 15", passed, refused)
	}
	if got := r.taskRow(task.ID); got.Status != tasks.StatusLimitReached || got.Steps != 5 {
		t.Fatalf("task = %s with %d steps, want limit_reached with 5", got.Status, got.Steps)
	}
	if n := r.count(`select count(*) from activity where agent_id = $1 and kind = 'tool_call'`, a.ID); n != callers {
		t.Fatalf("%d tool_call rows, want %d", n, callers)
	}
	if n := r.count(`select count(*) from activity where task_id = $1 and input->>'event' = 'limit_reached'`, task.ID); n != 1 {
		t.Fatalf("%d limit_reached task rows, want 1", n)
	}
}

func TestStartTask_ClaimsQueuedOwnerTask(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	task := r.ownerTask(a, 30)
	s := connect(t, r.srv.URL, key)
	for range 2 {
		got := mustOK(t, call(t, s, "start_task", map[string]any{"goal": "my own goal"}))
		if got["task_id"] != task.ID.String() || got["prompt"] != task.Prompt || got["status"] != tasks.StatusRunning {
			t.Fatalf("start_task = %v, want the owner's task %s", got, task.ID)
		}
	}
	if got := r.taskRow(task.ID); got.Status != tasks.StatusRunning || got.Steps != 0 {
		t.Fatalf("task = %s with %d steps, want running with none (start_task is not a step)", got.Status, got.Steps)
	}
	if n := r.count(`select count(*) from activity where task_id = $1 and tool = 'start_task'`, task.ID); n != 2 {
		t.Fatalf("%d start_task rows on the task, want 2", n)
	}
}

func TestStartTask_AfterStopOrLimit_OnlyClaimsOwnerTask(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	s := connect(t, r.srv.URL, key)
	tasksOf := `select count(*) from tasks where agent_id = $1`

	stopped := r.ownerTask(a, 30)
	if _, err := r.tasks.Stop(context.Background(), r.q, stopped); err != nil {
		t.Fatal(err)
	}
	mustRefuse(t, call(t, s, "start_task", map[string]any{"goal": "again"}), msgStartRefused)
	mustRefuse(t, call(t, s, "get_budget", nil), msgTaskStopped)
	if n := r.count(tasksOf, a.ID); n != 1 {
		t.Fatalf("%d tasks after a refused start, want 1", n)
	}

	limited := r.ownerTask(a, 1)
	if got := mustOK(t, call(t, s, "start_task", map[string]any{"goal": "again"})); got["task_id"] != limited.ID.String() {
		t.Fatalf("start_task = %v, want the owner's queued task %s", got, limited.ID)
	}
	mustOK(t, call(t, s, "get_budget", nil))
	mustRefuse(t, call(t, s, "get_budget", nil), msgTaskLimit)
	mustRefuse(t, call(t, s, "start_task", map[string]any{"goal": "again"}), msgStartRefused)
	mustRefuse(t, call(t, s, "get_budget", nil), msgTaskLimit)
	if n := r.count(tasksOf, a.ID); n != 2 {
		t.Fatalf("%d tasks after a refused start, want 2", n)
	}

	next := r.ownerTask(a, 30)
	if got := mustOK(t, call(t, s, "start_task", map[string]any{"goal": "again"})); got["task_id"] != next.ID.String() {
		t.Fatalf("start_task = %v, want the owner's queued task %s", got, next.ID)
	}
	mustOK(t, call(t, s, "get_budget", nil))
}

func TestStartTask_ConcurrentWithNoTask_OpensOne(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	const callers = 20
	ids := make([]any, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range callers {
		wg.Go(func() {
			<-start
			res, err := callOnce(r.srv.URL, key, "start_task", map[string]any{"goal": "race"})
			switch {
			case err != nil:
				t.Errorf("call %d: %v", i, err)
			case res.IsError:
				t.Errorf("call %d: %s", i, text(res))
			default:
				ids[i] = structured(t, res.StructuredContent)["task_id"]
			}
		})
	}
	close(start)
	wg.Wait()
	for i, id := range ids {
		if id == nil || id != ids[0] {
			t.Errorf("call %d got task %v, call 0 got %v", i, id, ids[0])
		}
	}
	if n := r.count(`select count(*) from tasks where agent_id = $1`, a.ID); n != 1 {
		t.Fatalf("%d tasks, want 1", n)
	}
}

func TestFinishTask_EndsDone_ThenCallsRunWithNoTask(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	s := connect(t, r.srv.URL, key)
	first := mustOK(t, call(t, s, "start_task", map[string]any{"goal": "check the budget"}))["task_id"].(string)
	if got := mustOK(t, call(t, s, "finish_task", map[string]any{"summary": "budget is fine"})); got["task_id"] != first || got["status"] != tasks.StatusDone {
		t.Fatalf("finish_task = %v", got)
	}
	if got := r.taskRow(uuid.MustParse(first)); got.Status != tasks.StatusDone || got.Summary != "budget is fine" || got.Steps != 1 {
		t.Fatalf("task = %+v, want done with the summary and one step (finish_task counts)", got)
	}
	mustOK(t, call(t, s, "get_budget", nil))
	if n := r.count(`select count(*) from activity where agent_id = $1 and tool = 'get_budget' and task_id is null`, a.ID); n != 1 {
		t.Fatalf("%d get_budget rows with no task, want 1", n)
	}
	mustRefuse(t, call(t, s, "finish_task", map[string]any{"summary": ""}), msgNoOpenTask)
	if second := mustOK(t, call(t, s, "start_task", map[string]any{"goal": "next"}))["task_id"]; second == first {
		t.Fatal("start_task after done returned the finished task")
	}
}

func TestToolCall_NoTask_RunsAndLogsNullTask(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	mustOK(t, call(t, connect(t, r.srv.URL, key), "get_budget", nil))
	if n := r.count(`select count(*) from activity where agent_id = $1 and kind = 'tool_call' and tool = 'get_budget' and task_id is null`, a.ID); n != 1 {
		t.Fatalf("%d rows, want 1 with no task", n)
	}
	if n := r.count(`select count(*) from tasks where agent_id = $1`, a.ID); n != 0 {
		t.Fatalf("a call with no task opened %d tasks", n)
	}
}

func TestToolCall_RefusedArgumentsAreLoggedAndCounted(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	s := connect(t, r.srv.URL, key)
	id := uuid.MustParse(mustOK(t, call(t, s, "start_task", map[string]any{"goal": "g"}))["task_id"].(string))
	if res := call(t, s, "start_task", map[string]any{"goal": "g", "amount": "1"}); !res.IsError {
		t.Error("start_task accepted an extra property")
	}
	if res := call(t, s, "finish_task", map[string]any{"summary": "s", "pay_to": "x"}); !res.IsError {
		t.Error("finish_task accepted an extra property")
	}
	args := payArgs()
	args["amount"] = "1"
	if res := call(t, s, "pay_x402", args); !res.IsError {
		t.Error("pay_x402 accepted an amount")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := s.CallTool(ctx, &sdk.CallToolParams{Name: "no_such_tool"}); err == nil {
		t.Error("an unknown tool was answered")
	}
	if got := r.taskRow(id); got.Steps != 3 || got.Status != tasks.StatusRunning {
		t.Fatalf("task = %s with %d steps, want running with 3 (finish_task, pay_x402, the unknown tool)", got.Status, got.Steps)
	}
	for _, tool := range []string{"finish_task", "pay_x402", "no_such_tool"} {
		if n := r.count(`select count(*) from activity where task_id = $1 and tool = $2 and output ? 'error'`, id, tool); n != 1 {
			t.Errorf("%s: %d refused rows on the task, want 1", tool, n)
		}
	}
	if n := purchaseCount(t, r, a); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestPayX402_InTask_PurchaseLinksToTask(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{}) // no allowed seller: declined, but the purchase row is written
	task := r.ownerTask(a, 30)
	url, _ := sellerAsking402(t)
	got := mustOK(t, call(t, connect(t, r.srv.URL, key), "pay_x402", map[string]any{"url": url, "request_id": "linked"}))
	if got["status"] != "declined" {
		t.Fatalf("pay_x402 = %v", got)
	}
	if n := r.count(`select count(*) from purchases where agent_id = $1 and task_id = $2`, a.ID, task.ID); n != 1 {
		t.Fatalf("%d purchases linked to the task, want 1", n)
	}
}

func TestActivity_ToolCallRowIsRedacted(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	url, _ := sellerAsking402(t)
	body := `{"note":"my key is ` + key + `","client_secret":"x-secret-x"}`
	call(t, connect(t, r.srv.URL, key), "pay_x402", map[string]any{"url": url, "request_id": "r", "method": "POST", "body": body})
	var stored string
	if err := r.pool.QueryRow(context.Background(), `select input::text || output::text from activity where agent_id = $1 and tool = 'pay_x402'`, a.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, key) || strings.Contains(stored, "x-secret-x") || !strings.Contains(stored, "[redacted]") {
		t.Fatalf("stored row: %s", stored)
	}
}
