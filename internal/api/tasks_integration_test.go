//go:build integration

package api_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/tasks"
)

func tasksPath(agent uuid.UUID, suffix string) string {
	return "/v1/agents/" + agent.String() + "/tasks" + suffix
}

// createTask queues a task through the API and returns it.
func (e *env) createTask(token string, agent uuid.UUID, body string) api.Task {
	e.t.Helper()
	rec := e.call(http.MethodPost, tasksPath(agent, ""), token, uuid.NewString(), body)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create task: %d %s", rec.Code, rec.Body)
	}
	var task api.Task
	decode(e.t, rec, &task)
	return task
}

// insertTask stores a queued task for the agent, for tests that need one without the API.
func (e *env) insertTask(agent uuid.UUID) uuid.UUID {
	e.t.Helper()
	t, err := e.tasks.Create(context.Background(), db.New(e.pool), agent, "p", tasks.BrainLLM, e.tasks.Defaults())
	if err != nil {
		e.t.Fatal(err)
	}
	return t.ID
}

func (e *env) taskEvents(task uuid.UUID, event string) int {
	return e.count(`select count(*) from activity where task_id = $1 and kind = 'task' and input->>'event' = $2`, task, event)
}

func TestTasks_Create_Duplicate(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	body := `{"prompt":"buy a sticker","max_steps":5}`
	first := e.call(http.MethodPost, tasksPath(agent, ""), token, "k1", body)
	second := e.call(http.MethodPost, tasksPath(agent, ""), token, "k1", body)
	if first.Code != http.StatusCreated || second.Code != http.StatusCreated || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var task api.Task
	decode(t, first, &task)
	if n := e.count(`select count(*) from tasks where agent_id = $1`, agent); n != 1 {
		t.Fatalf("%d tasks, want 1", n)
	}
	if n := e.taskEvents(task.Id, "created"); n != 1 {
		t.Fatalf("%d created rows, want 1", n)
	}
}

func TestTasks_Create_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	body := `{"prompt":"buy a sticker"}`
	same := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, tasksPath(agent, ""), token, "same", body)
	})
	for i, rec := range same {
		if rec.Code != http.StatusCreated || rec.Body.String() != same[0].Body.String() {
			t.Fatalf("same key, call %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	other := e.insertAgent(owner)
	created, open := 0, 0
	for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, tasksPath(other, ""), token, uuid.NewString(), body)
	}) {
		switch {
		case rec.Code == http.StatusCreated:
			created++
		case rec.Code == http.StatusConflict && reasonOf(t, rec) == "task_open":
			open++
		default:
			t.Errorf("different keys: %d %s", rec.Code, rec.Body)
		}
	}
	if created != 1 || open != 19 {
		t.Fatalf("%d created and %d task_open, want 1 and 19", created, open)
	}
	if n := e.count(`select count(*) from tasks`); n != 2 {
		t.Fatalf("%d tasks, want one per agent", n)
	}
}

func TestTasks_Create_LimitsAboveMaximumRefused(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	for _, body := range []string{
		`{"prompt":"p","max_steps":31}`, `{"prompt":"p","max_steps":0}`,
		`{"prompt":"p","max_seconds":301}`, `{"prompt":"p","max_seconds":-1}`,
		`{"prompt":"p","max_cost":"0.51"}`, `{"prompt":"p","max_cost":"0"}`, `{"prompt":"p","max_cost":"-1"}`,
		`{"prompt":"p","brain":"gpt"}`, `{"prompt":""}`, `{"prompt":"` + strings.Repeat("a", 4001) + `"}`,
		`{"prompt":"p","amount":"1"}`, `{}`,
	} {
		if rec := e.call(http.MethodPost, tasksPath(agent, ""), token, uuid.NewString(), body); rec.Code != http.StatusBadRequest || reasonOf(t, rec) != "invalid_request" {
			t.Errorf("%.60s: %d %s", body, rec.Code, rec.Body)
		}
	}
	task := e.createTask(token, agent, `{"prompt":"`+strings.Repeat("é", 4000)+`"}`)
	if task.MaxSteps != 30 || task.MaxSeconds != 300 || task.MaxCost != "0.50" || task.Brain != "llm" || task.Status != "queued" ||
		task.Cost != "0.00" || task.Steps != 0 || task.StartedAt != nil || task.EndedAt != nil {
		t.Fatalf("defaults: %+v", task)
	}
	e.stop(token, agent, task.Id)
	task = e.createTask(token, agent, `{"prompt":"p","brain":"script","max_steps":2,"max_seconds":60,"max_cost":"0.25"}`)
	if task.MaxSteps != 2 || task.MaxSeconds != 60 || task.MaxCost != "0.25" || task.Brain != "script" {
		t.Fatalf("limits: %+v", task)
	}
}

func TestTasks_Create_ClosedAgentRefused(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	agent := e.mustCreateAgent(token)
	if rec := e.call(http.MethodDelete, "/v1/agents/"+agent.Id.String(), token, uuid.NewString(), ""); rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(http.MethodPost, tasksPath(agent.Id, ""), token, uuid.NewString(), `{"prompt":"p"}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "agent_closed" {
		t.Fatalf("closed agent: %d %s", rec.Code, rec.Body)
	}
}

func (e *env) stop(token string, agent, task uuid.UUID) {
	e.t.Helper()
	if rec := e.call(http.MethodPost, tasksPath(agent, "/"+task.String()+"/stop"), token, uuid.NewString(), ""); rec.Code != http.StatusOK {
		e.t.Fatalf("stop: %d %s", rec.Code, rec.Body)
	}
}

func TestTasks_Stop_Duplicate(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	task := e.createTask(token, agent, `{"prompt":"p"}`)
	path := tasksPath(agent, "/"+task.Id.String()+"/stop")
	first := e.call(http.MethodPost, path, token, "s1", "")
	second := e.call(http.MethodPost, path, token, "s1", "")
	if first.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var stopped api.Task
	decode(t, first, &stopped)
	if stopped.Status != "stopped" || stopped.StartedAt != nil || stopped.EndedAt == nil {
		t.Fatalf("stopped task: %+v", stopped)
	}
	if n := e.taskEvents(task.Id, "stopped"); n != 1 {
		t.Fatalf("%d stopped rows, want 1", n)
	}
	if rec := e.call(http.MethodPost, path, token, "s2", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "task_not_open" {
		t.Fatalf("a new key on an ended task: %d %s", rec.Code, rec.Body)
	}
}

func TestTasks_Stop_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	task := e.createTask(token, agent, `{"prompt":"p"}`)
	path := tasksPath(agent, "/"+task.Id.String()+"/stop")
	ok, notOpen := 0, 0
	for _, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, path, token, uuid.NewString(), "")
	}) {
		switch {
		case rec.Code == http.StatusOK:
			ok++
		case rec.Code == http.StatusConflict && reasonOf(t, rec) == "task_not_open":
			notOpen++
		default:
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
	if ok != 1 || notOpen != 19 {
		t.Fatalf("%d stopped and %d task_not_open, want 1 and 19", ok, notOpen)
	}
	if n := e.taskEvents(task.Id, "stopped"); n != 1 {
		t.Fatalf("%d stopped rows, want 1", n)
	}
}

func TestTasks_GetAndListNewestFirst(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	var ids []uuid.UUID
	for range 3 {
		task := e.createTask(token, agent, `{"prompt":"p"}`)
		e.stop(token, agent, task.Id)
		ids = append(ids, task.Id)
	}
	var list []api.Task
	decode(t, e.call(http.MethodGet, tasksPath(agent, "?limit=2"), token, "", ""), &list)
	if len(list) != 2 || list[0].Id != ids[2] || list[1].Id != ids[1] {
		t.Fatalf("list = %+v, want the two newest first", list)
	}
	for _, bad := range []string{"0", "101", "x"} {
		if rec := e.call(http.MethodGet, tasksPath(agent, "?limit="+bad), token, "", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("limit %s: %d", bad, rec.Code)
		}
	}
	var one api.Task
	decode(t, e.call(http.MethodGet, tasksPath(agent, "/"+ids[0].String()), token, "", ""), &one)
	if one.Id != ids[0] || one.Status != "stopped" {
		t.Fatalf("get = %+v", one)
	}
}

func TestP6_AnotherOwnersTaskIs404(t *testing.T) {
	e := newEnv(t)
	aID, a := e.signUp("a@example.com")
	bID, _ := e.signUp("b@example.com")
	own, sibling := e.insertAgent(aID), e.insertAgent(aID)
	theirs := e.insertTask(e.insertAgent(bID))
	siblings := e.insertTask(sibling)
	for _, task := range []uuid.UUID{theirs, siblings, uuid.New()} {
		for _, r := range []struct{ method, path string }{
			{http.MethodGet, tasksPath(own, "/"+task.String())},
			{http.MethodPost, tasksPath(own, "/"+task.String()+"/stop")},
		} {
			if rec := e.call(r.method, r.path, a, uuid.NewString(), ""); rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
				t.Errorf("%s %s: %d %s", r.method, r.path, rec.Code, rec.Body)
			}
		}
	}
	if n := e.count(`select count(*) from tasks where status = 'stopped'`); n != 0 {
		t.Fatalf("%d tasks were stopped through another agent's path", n)
	}
}

func TestActivity_ListNewestFirst_OwnerOnly(t *testing.T) {
	e := newEnv(t)
	aID, a := e.signUp("a@example.com")
	bID, _ := e.signUp("b@example.com")
	own, theirs := e.insertAgent(aID), e.insertAgent(bID)
	e.record(theirs, "get_budget")
	for _, tool := range []string{"get_budget", "pay_x402", "list_purchases"} {
		e.record(own, tool)
	}
	var list []api.Activity
	decode(t, e.call(http.MethodGet, "/v1/agents/"+own.String()+"/activity?limit=2", a, "", ""), &list)
	if len(list) != 2 || list[0].Tool != "list_purchases" || list[1].Tool != "pay_x402" || list[0].Kind != "tool_call" || list[0].TaskId != nil {
		t.Fatalf("activity = %+v, want the two newest first", list)
	}
	for _, bad := range []string{"0", "201"} {
		if rec := e.call(http.MethodGet, "/v1/agents/"+own.String()+"/activity?limit="+bad, a, "", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("limit %s: %d", bad, rec.Code)
		}
	}
	if rec := e.call(http.MethodGet, "/v1/agents/"+theirs.String()+"/activity", a, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("another owner's activity: %d %s", rec.Code, rec.Body)
	}
}

func (e *env) record(agent uuid.UUID, tool string) {
	e.t.Helper()
	err := e.tasks.Record(context.Background(), db.New(e.pool), tasks.Entry{AgentID: agent, Kind: tasks.KindToolCall, Tool: tool, Input: map[string]any{}, Output: map[string]any{"ok": true}})
	if err != nil {
		e.t.Fatal(err)
	}
}

// sseEvent is one event read off an activity stream.
type sseEvent struct {
	id   string
	data api.Activity
}

// openStream connects to the agent's activity stream and returns its events as they arrive.
func openStream(t *testing.T, ctx context.Context, url, token, lastEventID string) <-chan sseEvent {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec,bodyclose // a test server on loopback; the reader goroutine closes the body
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	events := make(chan sseEvent, 16)
	go func() {
		defer close(events)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				ev.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.data)
			case line == "" && ev.data.Id != uuid.Nil:
				events <- ev
				ev = sseEvent{}
			}
		}
	}()
	return events
}

func next(t *testing.T, events <-chan sseEvent) sseEvent {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("the stream ended")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5 seconds")
	}
	return sseEvent{}
}

func TestActivityStream_StreamsEachCall(t *testing.T) {
	e := newEnv(t)
	aID, a := e.signUp("a@example.com")
	bID, _ := e.signUp("b@example.com")
	own, theirs := e.insertAgent(aID), e.insertAgent(bID)
	e.record(own, "before_connect")
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	url := srv.URL + "/v1/agents/" + own.String() + "/activity/stream"
	events := openStream(t, ctx, url, a, "")
	time.Sleep(100 * time.Millisecond) // let the stream take its starting point before the rows below exist
	var want []string
	for i := range 3 {
		e.record(theirs, "not_yours")
		tool := fmt.Sprintf("tool_%d", i)
		e.record(own, tool)
		want = append(want, tool)
	}
	var seen []sseEvent
	for _, tool := range want {
		ev := next(t, events)
		if ev.data.Tool != tool || ev.id != ev.data.Id.String() {
			t.Fatalf("event %q (id %s), want %s", ev.data.Tool, ev.id, tool)
		}
		seen = append(seen, ev)
	}
	cancel()

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	resumed := openStream(t, ctx2, url, a, seen[0].id)
	for _, want := range seen[1:] {
		if ev := next(t, resumed); ev.id != want.id {
			t.Fatalf("resumed with %s, want %s", ev.id, want.id)
		}
	}
}

// openOwnStream starts a stream on a new agent with no rows yet, so every row recorded after it opens is new. reopen
// opens another stream on the same agent, resuming from a Last-Event-ID.
func openOwnStream(t *testing.T, e *env) (agent uuid.UUID, events <-chan sseEvent, reopen func(lastEventID string) <-chan sseEvent) {
	t.Helper()
	ownerID, token := e.signUp("a@example.com")
	agent = e.insertAgent(ownerID)
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	url := srv.URL + "/v1/agents/" + agent.String() + "/activity/stream"
	events = openStream(t, ctx, url, token, "")
	time.Sleep(100 * time.Millisecond) // let the stream take its starting point before any row exists
	return agent, events, func(lastEventID string) <-chan sseEvent { return openStream(t, ctx, url, token, lastEventID) }
}

// expectQuiet fails if the stream sends anything more within a few polls.
func expectQuiet(t *testing.T, events <-chan sseEvent) {
	t.Helper()
	select {
	case ev := <-events:
		t.Fatalf("an extra event %s (%q)", ev.id, ev.data.Tool)
	case <-time.After(300 * time.Millisecond):
	}
}

// earlierID returns a uuidv7 whose timestamp is ms milliseconds before id's, as a row created before id would have.
func earlierID(id uuid.UUID, ms uint64) uuid.UUID {
	at := binary.BigEndian.Uint64(append([]byte{0, 0}, id[:6]...)) - ms
	var stamp [8]byte
	binary.BigEndian.PutUint64(stamp[:], at)
	out := id
	copy(out[:6], stamp[2:])
	return out
}

func TestStreamActivity_LateCommitIsDelivered(t *testing.T) {
	e := newEnv(t)
	agent, events, _ := openOwnStream(t, e)
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var late uuid.UUID
	if err := tx.QueryRow(ctx, `insert into activity (agent_id, kind, tool) values ($1, $2, 'late') returning id`, agent, tasks.KindToolCall).Scan(&late); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // so the newer row's uuidv7 is clearly later
	e.record(agent, "newer")
	if newer := next(t, events); newer.data.Tool != "newer" {
		t.Fatalf("first event %q", newer.data.Tool)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, events); ev.data.Tool != "late" || ev.data.Id != late || ev.id != "" {
		t.Fatalf("event %q (data id %s, event id %q), want the late row %s with no event id", ev.data.Tool, ev.data.Id, ev.id, late)
	}
	expectQuiet(t, events)
}

// Regression: a late row sent with its own ID as the event id moved Last-Event-ID back, so a reconnect sent the
// newer rows again.
func TestStreamActivity_ResumeAfterLateRowRepeatsNothing(t *testing.T) {
	e := newEnv(t)
	agent, events, reopen := openOwnStream(t, e)
	e.record(agent, "newer")
	newer := next(t, events)
	late := earlierID(newer.data.Id, 500)
	if _, err := e.pool.Exec(context.Background(), `insert into activity (id, agent_id, kind, tool) values ($1, $2, $3, 'late')`, late, agent, tasks.KindToolCall); err != nil {
		t.Fatal(err)
	}
	lastEventID := newer.id
	if ev := next(t, events); ev.data.Id != late {
		t.Fatalf("event %q, want the late row", ev.data.Tool)
	} else if ev.id != "" {
		lastEventID = ev.id // EventSource keeps the last id it saw
	}
	expectQuiet(t, reopen(lastEventID))
}

func TestStreamActivity_NoRepeatsAcrossTheWindow(t *testing.T) {
	e := newEnv(t)
	agent, events, _ := openOwnStream(t, e)
	const rows = 1000 // ten times the stream's batch, all inside one window
	if _, err := e.pool.Exec(context.Background(), `insert into activity (agent_id, kind, tool) select $1, $2, 'bulk_' || n from generate_series(1, $3::int) n`, agent, tasks.KindToolCall, rows); err != nil {
		t.Fatal(err)
	}
	seen := map[uuid.UUID]bool{}
	for range rows {
		ev := next(t, events)
		if seen[ev.data.Id] {
			t.Fatalf("%s (%q) arrived twice", ev.data.Id, ev.data.Tool)
		}
		seen[ev.data.Id] = true
	}
	expectQuiet(t, events)
}

// spend stores one purchase of the task, for the Spent figure.
func (e *env) spend(agent, task uuid.UUID, rail, source, currency, status string, micros int64) {
	e.t.Helper()
	_, err := e.pool.Exec(context.Background(),
		`insert into purchases (agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status)
		 values ($1, $2, 'seller.test', $3, $4, $5, $6, $7, $8)`,
		agent, task, rail, source, uuid.NewString(), micros, currency, status)
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestTasks_Spent_SumsApprovedPurchasesPerCurrency(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	var ids []uuid.UUID
	for range 3 {
		task := e.createTask(token, agent, `{"prompt":"p"}`)
		e.stop(token, agent, task.Id)
		ids = append(ids, task.Id)
	}
	// ids[0]: two card purchases and a wallet purchase; the declined, refunded and unsettled ones do not count.
	e.spend(agent, ids[0], "checkout", "card", "USD", "approved", 10_000_000)
	e.spend(agent, ids[0], "checkout", "card", "USD", "approved", 8_000_000)
	e.spend(agent, ids[0], "x402", "wallet", "USDC", "approved", 1_000_000)
	for _, status := range []string{"declined", "refunded", "reserved", "paying", "expired", "paid_no_delivery"} {
		e.spend(agent, ids[0], "checkout", "card", "USD", status, 7_000_000)
	}
	e.spend(agent, ids[1], "x402", "wallet", "USDC", "approved", 2_500_000)
	// ids[2] has none.
	want := map[uuid.UUID][]api.TaskSpend{
		ids[0]: {{Amount: "18.00", Currency: "USD"}, {Amount: "1.00", Currency: "USDC"}},
		ids[1]: {{Amount: "2.50", Currency: "USDC"}},
		ids[2]: {},
	}
	var list []api.Task
	decode(t, e.call(http.MethodGet, tasksPath(agent, ""), token, "", ""), &list)
	if len(list) != 3 {
		t.Fatalf("list = %+v", list)
	}
	for _, task := range list {
		if !reflect.DeepEqual(task.Spent, want[task.Id]) {
			t.Errorf("list: task %s spent = %+v, want %+v", task.Id, task.Spent, want[task.Id])
		}
	}
	for id, spent := range want {
		var one api.Task
		decode(t, e.call(http.MethodGet, tasksPath(agent, "/"+id.String()), token, "", ""), &one)
		if !reflect.DeepEqual(one.Spent, spent) {
			t.Errorf("get: task %s spent = %+v, want %+v", id, one.Spent, spent)
		}
	}
	// An empty list is [] on the wire, never null.
	rec := e.call(http.MethodGet, tasksPath(agent, "/"+ids[2].String()), token, "", "")
	if !strings.Contains(rec.Body.String(), `"spent":[]`) {
		t.Errorf("a task with no purchases should send \"spent\":[]: %s", rec.Body)
	}
}

func TestTasks_Spent_NeverCountsAnotherAgentsPurchase(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	mine, other := e.insertAgent(owner), e.insertAgent(owner)
	task := e.createTask(token, mine, `{"prompt":"p"}`)
	otherTask := e.insertTask(other)
	e.spend(other, otherTask, "x402", "wallet", "USDC", "approved", 9_000_000)
	var got api.Task
	decode(t, e.call(http.MethodGet, tasksPath(mine, "/"+task.Id.String()), token, "", ""), &got)
	if len(got.Spent) != 0 {
		t.Fatalf("spent = %+v, want none", got.Spent)
	}
}
