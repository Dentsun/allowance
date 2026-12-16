//go:build integration

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/tasks"
)

const claimPath = "/runner/tasks/claim"

func stepsPath(task uuid.UUID) string { return "/runner/tasks/" + task.String() + "/steps" }

// runner sends one runner request with the agent key as the bearer token.
func (e *env) runner(ctx context.Context, path, agentKey, idemKey, body string) *httptest.ResponseRecorder {
	return e.callCtx(ctx, http.MethodPost, path, agentKey, idemKey, body)
}

// claimed queues a task for a new agent of the owner and claims it, returning the agent key and the running task.
func (e *env) claimed(token, body string) (string, api.Task) {
	e.t.Helper()
	agent := e.mustCreateAgent(token)
	e.createTask(token, agent.Id, body)
	rec := e.runner(context.Background(), claimPath, agent.Key, uuid.NewString(), "{}")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("claim: %d %s", rec.Code, rec.Body)
	}
	var task api.Task
	decode(e.t, rec, &task)
	return agent.Key, task
}

func TestRunner_Claim_Duplicate(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	agent := e.mustCreateAgent(token)
	queued := e.createTask(token, agent.Id, `{"prompt":"p","brain":"script"}`)
	first := e.runner(context.Background(), claimPath, agent.Key, "c1", "{}")
	second := e.runner(context.Background(), claimPath, agent.Key, "c1", "{}")
	if first.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var task api.Task
	decode(t, first, &task)
	if task.Id != queued.Id || task.Status != "running" || task.Prompt != "p" || task.MaxSteps != 30 || task.StartedAt == nil {
		t.Fatalf("claimed %+v", task)
	}
	if n := e.taskEvents(task.Id, "claimed"); n != 1 {
		t.Fatalf("%d claimed rows, want 1", n)
	}
	if rec := e.runner(context.Background(), claimPath, agent.Key, "c2", "{}"); rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
		t.Fatalf("claim of a running task: %d %s", rec.Code, rec.Body)
	}
}

func TestRunner_Claim_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	token := e.signUpToken("a@example.com")
	agent := e.mustCreateAgent(token)
	e.createTask(token, agent.Id, `{"prompt":"p"}`)
	ok, missing := 0, 0
	for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.runner(ctx, claimPath, agent.Key, uuid.NewString(), "{}")
	}) {
		switch rec.Code {
		case http.StatusOK:
			ok++
		case http.StatusNotFound:
			missing++
		default:
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	if ok != 1 || missing != 19 {
		t.Fatalf("%d claims and %d 404s, want 1 and 19", ok, missing)
	}
}

func TestRunner_Steps_Duplicate(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	key, task := e.claimed(token, `{"prompt":"p"}`)
	body := `{"cost_micro":1000,"note":"turn 1"}`
	first := e.runner(context.Background(), stepsPath(task.Id), key, "r1", body)
	second := e.runner(context.Background(), stepsPath(task.Id), key, "r1", body)
	if first.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var got api.Task
	decode(t, first, &got)
	if got.Cost != "0.001" || got.Status != "running" || got.Steps != 0 {
		t.Fatalf("after one report: %+v", got)
	}
	if n := e.taskEvents(task.Id, "cost"); n != 1 {
		t.Fatalf("%d cost rows, want 1", n)
	}
	for _, bad := range []string{`{"cost_micro":-1,"note":""}`, `{"cost_micro":1000000000001,"note":""}`,
		`{"cost_micro":1,"note":"` + strings.Repeat("n", 501) + `"}`, `{"cost_micro":1,"note":"","amount":"1"}`, `{"cost_micro":1.5,"note":""}`} {
		if rec := e.runner(context.Background(), stepsPath(task.Id), key, uuid.NewString(), bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%.60s: %d %s", bad, rec.Code, rec.Body)
		}
	}
}

func TestRunner_Steps_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	token := e.signUpToken("a@example.com")
	key, task := e.claimed(token, `{"prompt":"p"}`)
	for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.runner(ctx, stepsPath(task.Id), key, uuid.NewString(), `{"cost_micro":1000,"note":""}`)
	}) {
		if rec.Code != http.StatusOK {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	if n := e.count(`select cost_micro from tasks where id = $1`, task.Id); n != 20_000 {
		t.Fatalf("cost = %d micros, want 20000", n)
	}
}

func TestTask_CostReport_OverCap_LimitReached(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	key, task := e.claimed(token, `{"prompt":"p","max_cost":"0.01"}`)
	rec := e.runner(context.Background(), stepsPath(task.Id), key, uuid.NewString(), `{"cost_micro":10001,"note":"big turn"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("report over the cap: %d %s", rec.Code, rec.Body)
	}
	var got api.Task
	decode(t, rec, &got)
	if got.Status != "limit_reached" || got.Cost != "0.010001" || got.EndedAt == nil {
		t.Fatalf("after the report: %+v", got)
	}
	gate, err := e.tasks.Step(context.Background(), db.New(e.pool), task.AgentId)
	if err != nil || gate.Refused != tasks.StatusLimitReached || gate.Task == nil || *gate.Task != task.Id {
		t.Fatalf("the next tool call: %+v, %v; want refused limit_reached", gate, err)
	}
	if rec := e.runner(context.Background(), stepsPath(task.Id), key, uuid.NewString(), `{"cost_micro":1,"note":""}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "task_not_open" {
		t.Fatalf("a report after the end: %d %s", rec.Code, rec.Body)
	}
	if n := e.taskEvents(task.Id, "limit_reached"); n != 1 {
		t.Fatalf("%d limit_reached rows, want 1", n)
	}
}

func TestRunner_RoutesNeedALiveAgentKey(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	closed := e.mustCreateAgent(token)
	if rec := e.call(http.MethodDelete, "/v1/agents/"+closed.Id.String(), token, uuid.NewString(), ""); rec.Code != http.StatusOK {
		t.Fatalf("close: %d", rec.Code)
	}
	live := e.mustCreateAgent(token)
	for name, bearer := range map[string]string{"none": "", "owner JWT": token, "closed agent": closed.Key, "unknown key": "alw_" + strings.Repeat("0", 43)} {
		for _, path := range []string{claimPath, stepsPath(uuid.New())} {
			rec := e.runner(context.Background(), path, bearer, uuid.NewString(), "{}")
			if rec.Code != http.StatusUnauthorized || reasonOf(t, rec) != "unauthorized" || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s on %s: %d %s %q", name, path, rec.Code, rec.Body, rec.Header().Get("WWW-Authenticate"))
			}
		}
	}
	for _, path := range []string{claimPath, stepsPath(uuid.New())} {
		if rec := e.runner(context.Background(), path, live.Key, "", "{}"); rec.Code != http.StatusBadRequest {
			t.Errorf("%s with no Idempotency-Key: %d %s", path, rec.Code, rec.Body)
		}
	}
}

// Idempotency rows are keyed by the owner, so the runner namespaces the key by agent: two agents of one owner with
// the same key and body each get their own reply.
func TestRunner_SameKeyTwoAgents_EachGetsItsOwnReply(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	a, b := e.mustCreateAgent(token), e.mustCreateAgent(token)
	taskA := e.createTask(token, a.Id, `{"prompt":"a"}`)
	taskB := e.createTask(token, b.Id, `{"prompt":"b"}`)
	for agentKey, want := range map[string]uuid.UUID{a.Key: taskA.Id, b.Key: taskB.Id} {
		rec := e.runner(context.Background(), claimPath, agentKey, "same", "{}")
		var got api.Task
		decode(t, rec, &got)
		if rec.Code != http.StatusOK || got.Id != want {
			t.Fatalf("claim: %d %s, want task %s", rec.Code, rec.Body, want)
		}
	}
	for name, key := range map[string]string{"missing": "", "219 characters": strings.Repeat("k", 219)} {
		if rec := e.runner(context.Background(), claimPath, a.Key, key, "{}"); rec.Code != http.StatusBadRequest || reasonOf(t, rec) != "invalid_request" {
			t.Errorf("%s key: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := e.runner(context.Background(), claimPath, a.Key, strings.Repeat("k", 218), "{}"); rec.Code != http.StatusNotFound {
		t.Errorf("218-character key: %d %s, want it accepted (nothing queued)", rec.Code, rec.Body)
	}
}

func runnerPurchasePath(id uuid.UUID) string { return "/runner/purchases/" + id.String() }

// waitingFor makes an agent that confirms every purchase, claims a task for it and parks one of its purchases. It
// returns the agent's key and ID, the running task and the waiting purchase.
func (e *env) waitingFor(token string) (string, uuid.UUID, api.Task, uuid.UUID) {
	e.t.Helper()
	rec, agent := e.createAgent(token, uuid.NewString(), confirmAgentBody)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create agent: %d %s", rec.Code, rec.Body)
	}
	e.createTask(token, agent.Id, `{"prompt":"p"}`)
	claim := e.runner(context.Background(), claimPath, agent.Key, uuid.NewString(), "{}")
	if claim.Code != http.StatusOK {
		e.t.Fatalf("claim: %d %s", claim.Code, claim.Body)
	}
	var task api.Task
	decode(e.t, claim, &task)
	return agent.Key, agent.Id, task, e.waiting(agent.Id)
}

func TestRunnerPurchaseRead_OwnPurchaseOnly(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	key, agentID, _, purchase := e.waitingFor(token)

	rec := e.call(http.MethodGet, runnerPurchasePath(purchase), key, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("own purchase: %d %s", rec.Code, rec.Body)
	}
	var got map[string]any
	decode(t, rec, &got)
	if len(got) != 3 || got["id"] != purchase.String() || got["status"] != "awaiting_confirmation" || got["confirm_by"] != e.clk.Now().Add(15*time.Minute).UTC().Format(time.RFC3339) {
		t.Fatalf("own purchase = %v, want exactly id, status and confirm_by", got)
	}

	sibling := e.mustCreateAgent(token)
	stranger := e.mustCreateAgent(e.signUpToken("b@example.com"))
	for name, bearer := range map[string]string{"same owner": sibling.Key, "other owner": stranger.Key} {
		if rec := e.call(http.MethodGet, runnerPurchasePath(purchase), bearer, "", ""); rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	for name, path := range map[string]string{"unknown": runnerPurchasePath(uuid.New()), "malformed": "/runner/purchases/not-a-uuid"} {
		if rec := e.call(http.MethodGet, path, key, "", ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s ID: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := e.count(`select count(*) from purchases where agent_id = $1 and status = 'awaiting_confirmation'`, agentID); n != 1 {
		t.Fatalf("%d waiting purchases, want 1", n)
	}
}

func TestRunnerPurchaseRead_NeedsALiveAgentKey(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	key, agentID, _, purchase := e.waitingFor(token)
	if rec := e.call(http.MethodDelete, "/v1/agents/"+agentID.String(), token, uuid.NewString(), ""); rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body)
	}
	for name, bearer := range map[string]string{"none": "", "owner JWT": token, "closed agent": key, "unknown key": "alw_" + strings.Repeat("0", 43)} {
		rec := e.call(http.MethodGet, runnerPurchasePath(purchase), bearer, "", "")
		if rec.Code != http.StatusUnauthorized || reasonOf(t, rec) != "unauthorized" || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: %d %s %q", name, rec.Code, rec.Body, rec.Header().Get("WWW-Authenticate"))
		}
	}
}

// A read is not a tool call: it takes no step, adds no cost and writes no activity row, however often the runner polls.
func TestRunnerPurchaseRead_TakesNoStep(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	key, agentID, task, purchase := e.waitingFor(token)
	activity := e.count(`select count(*) from activity where agent_id = $1`, agentID)
	for range 5 {
		if rec := e.call(http.MethodGet, runnerPurchasePath(purchase), key, "", ""); rec.Code != http.StatusOK {
			t.Fatalf("read: %d %s", rec.Code, rec.Body)
		}
	}
	if steps, cost := e.count(`select steps from tasks where id = $1`, task.Id), e.count(`select cost_micro from tasks where id = $1`, task.Id); steps != 0 || cost != 0 {
		t.Errorf("after five reads: %d steps, %d micros; want none", steps, cost)
	}
	if n := e.count(`select count(*) from activity where agent_id = $1`, agentID); n != activity {
		t.Errorf("%d activity rows after the reads, want %d", n, activity)
	}
}

func TestRunner_StepsOnAnotherAgentsTask_404(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	_, task := e.claimed(token, `{"prompt":"p"}`)
	sibling := e.mustCreateAgent(token)
	stranger := e.mustCreateAgent(e.signUpToken("b@example.com"))
	for name, key := range map[string]string{"same owner": sibling.Key, "other owner": stranger.Key} {
		if rec := e.runner(context.Background(), stepsPath(task.Id), key, uuid.NewString(), `{"cost_micro":1,"note":""}`); rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := e.runner(context.Background(), "/runner/tasks/not-a-uuid/steps", sibling.Key, uuid.NewString(), `{"cost_micro":1,"note":""}`); rec.Code != http.StatusNotFound {
		t.Errorf("malformed task ID: %d %s", rec.Code, rec.Body)
	}
	if n := e.count(`select cost_micro from tasks where id = $1`, task.Id); n != 0 {
		t.Fatalf("cost = %d, want 0", n)
	}
}
