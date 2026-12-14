// Package tasks holds an agent's tasks and its activity log (ADR 0040, ADR 0041). A task is found by the agent, not by
// an MCP session: one task per agent can be open (queued or running), so the agent's newest task decides how its next
// tool call is treated. Every method takes the queries to run on, so the API runs them inside its idempotency
// transaction and MCP runs them on the pool.
package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
)

// Task statuses.
const (
	StatusQueued       = "queued"
	StatusRunning      = "running"
	StatusDone         = "done"
	StatusStopped      = "stopped"
	StatusFailed       = "failed"
	StatusLimitReached = "limit_reached"
)

// Brains label who drives a task. Claim does not filter on them.
const (
	BrainLLM     = "llm"
	BrainScript  = "script"
	BrainOutside = "outside"
)

// Activity kinds: one tool_call row per tools/call, one task row per change to a task, and one purchase row per
// purchase event (ADR 0083).
const (
	KindToolCall = "tool_call"
	KindTask     = "task"
	KindPurchase = "purchase"
)

var (
	// ErrOpen means the agent already has an open task.
	ErrOpen = errors.New("tasks: the agent already has an open task")
	// ErrNotOpen means the task has ended, or for a cost report, is not running.
	ErrNotOpen = errors.New("tasks: the task is not open")
	// ErrNotFound means no such task for this agent, or nothing is queued to claim.
	ErrNotFound = errors.New("tasks: no such task")
	// ErrStartRefused means the agent's last task was stopped, failed or reached a limit, so only the owner can give
	// it a new one.
	ErrStartRefused = errors.New("tasks: only the owner can give a new task")
)

// Limits bound one task. Each is above zero.
type Limits struct {
	Steps     int32
	Duration  time.Duration
	CostMicro int64
}

// Service runs tasks on an injected clock. Defaults are the limits a task gets when none are given.
type Service struct {
	clock    clock.Clock
	defaults Limits
}

// New returns a Service.
func New(clk clock.Clock, defaults Limits) *Service { return &Service{clock: clk, defaults: defaults} }

// Defaults returns the configured limits, which are also the most an owner may set.
func (s *Service) Defaults() Limits { return s.defaults }

// Create queues a task for the owner. ErrOpen when the agent already has an open task. Inside a transaction, a
// returned ErrOpen has aborted it.
func (s *Service) Create(ctx context.Context, q *db.Queries, agentID uuid.UUID, prompt, brain string, l Limits) (db.Task, error) {
	t, err := q.CreateTask(ctx, createParams(agentID, prompt, brain, StatusQueued, nil, l))
	if isUniqueViolation(err) {
		return db.Task{}, ErrOpen
	}
	if err != nil {
		return db.Task{}, err
	}
	return t, s.event(ctx, q, t, "created", map[string]any{"prompt": prompt, "brain": brain})
}

// Stop ends an open task as stopped. ErrNotOpen when it has already ended.
func (s *Service) Stop(ctx context.Context, q *db.Queries, t db.Task) (db.Task, error) {
	ended, err := s.end(ctx, q, t.ID, StatusStopped, "")
	if err != nil {
		return db.Task{}, err
	}
	return ended, s.event(ctx, q, ended, "stopped", nil)
}

// Claim moves the agent's queued task to running for a runner. ErrNotFound when nothing is queued, which includes a
// task another runner already claimed.
func (s *Service) Claim(ctx context.Context, q *db.Queries, agentID uuid.UUID) (db.Task, error) {
	t, err := q.ClaimQueuedTask(ctx, db.ClaimQueuedTaskParams{Now: s.clock.Now(), AgentID: agentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Task{}, ErrNotFound
	}
	if err != nil {
		return db.Task{}, err
	}
	return t, s.event(ctx, q, t, "claimed", nil)
}

// ReportCost adds a runner's model cost to its running task. The report that reaches the cap ends the task
// limit_reached and still succeeds. ErrNotFound when the task is not this agent's, ErrNotOpen when it is not running.
func (s *Service) ReportCost(ctx context.Context, q *db.Queries, agentID, taskID uuid.UUID, costMicro int64, note string) (db.Task, error) {
	if _, err := q.GetTaskForAgent(ctx, db.GetTaskForAgentParams{ID: taskID, AgentID: agentID}); errors.Is(err, pgx.ErrNoRows) {
		return db.Task{}, ErrNotFound
	} else if err != nil {
		return db.Task{}, err
	}
	t, err := q.AddTaskCost(ctx, db.AddTaskCostParams{CostMicro: costMicro, Now: s.clock.Now(), ID: taskID, AgentID: agentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Task{}, ErrNotOpen
	}
	if err != nil {
		return db.Task{}, err
	}
	if err := s.event(ctx, q, t, "cost", map[string]any{"cost_micro": costMicro, "note": note}); err != nil {
		return db.Task{}, err
	}
	if t.Status == StatusLimitReached {
		return t, s.event(ctx, q, t, StatusLimitReached, nil)
	}
	return t, nil
}

// Start serves start_task. An open task is returned, claimed first if it is queued, so a repeat call is harmless.
// With none open, a new running task is opened only if the agent has had no task or its last one ended done;
// otherwise ErrStartRefused comes back with that last task.
func (s *Service) Start(ctx context.Context, q *db.Queries, agentID uuid.UUID, goal string) (db.Task, error) {
	// A lost race (another start inserted, or a runner claimed) is settled by reading again; three reads always do.
	for range 3 {
		latest, err := q.LatestTask(ctx, agentID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return db.Task{}, err
		case latest.Status == StatusRunning:
			return latest, nil
		case latest.Status == StatusQueued:
			t, err := q.ClaimQueuedTask(ctx, db.ClaimQueuedTaskParams{Now: s.clock.Now(), AgentID: agentID})
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return db.Task{}, err
			}
			return t, s.event(ctx, q, t, "claimed", nil)
		case latest.Status != StatusDone:
			return latest, ErrStartRefused
		}
		now := s.clock.Now()
		t, err := q.CreateTask(ctx, createParams(agentID, goal, BrainOutside, StatusRunning, &now, s.defaults))
		if isUniqueViolation(err) {
			continue
		}
		if err != nil {
			return db.Task{}, err
		}
		return t, s.event(ctx, q, t, "started", map[string]any{"goal": goal})
	}
	return db.Task{}, errors.New("tasks: start_task kept losing races for the open task")
}

// Finish serves finish_task: the open task ends done with the summary. ErrNotOpen when there is no open task.
func (s *Service) Finish(ctx context.Context, q *db.Queries, agentID uuid.UUID, summary string) (db.Task, error) {
	latest, err := q.LatestTask(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !open(latest.Status)) {
		return db.Task{}, ErrNotOpen
	}
	if err != nil {
		return db.Task{}, err
	}
	t, err := s.end(ctx, q, latest.ID, StatusDone, summary)
	if err != nil {
		return db.Task{}, err
	}
	return t, s.event(ctx, q, t, "done", map[string]any{"summary": summary})
}

// Gate is what Step decided for one tool call. Task is the task the call belongs to (nil for none). Refused is the
// ended status that refuses the call, empty when the call may run.
type Gate struct {
	Task    *uuid.UUID
	Refused string
}

// Step gates one tool call by the agent's newest task. An open task takes a step, by one conditional update, so
// concurrent calls can never pass its limits; a task whose steps, time or cost are spent ends limit_reached and
// refuses. A task that ended stopped, failed or limit_reached refuses. No task, or one that ended done, lets the call
// run with no task.
func (s *Service) Step(ctx context.Context, q *db.Queries, agentID uuid.UUID) (Gate, error) {
	latest, err := q.LatestTask(ctx, agentID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Gate{}, nil
	case err != nil:
		return Gate{}, err
	case latest.Status == StatusDone:
		return Gate{}, nil
	case !open(latest.Status):
		return Gate{Task: &latest.ID, Refused: latest.Status}, nil
	}
	t, err := q.TakeStep(ctx, db.TakeStepParams{Now: s.clock.Now(), ID: latest.ID})
	if err == nil {
		return Gate{Task: &t.ID}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Gate{}, err
	}
	ended, err := s.end(ctx, q, latest.ID, StatusLimitReached, "")
	if err == nil {
		return Gate{Task: &ended.ID, Refused: StatusLimitReached}, s.event(ctx, q, ended, StatusLimitReached, nil)
	}
	if !errors.Is(err, ErrNotOpen) {
		return Gate{}, err
	}
	// Ended by someone else meanwhile: the owner's stop, a finish_task, or another call that hit the limit first.
	cur, err := q.GetTaskForAgent(ctx, db.GetTaskForAgentParams{ID: latest.ID, AgentID: agentID})
	if err != nil {
		return Gate{}, err
	}
	if cur.Status == StatusDone {
		return Gate{}, nil
	}
	return Gate{Task: &cur.ID, Refused: cur.Status}, nil
}

// Sweep ends every running task whose time is up, so a task that stops calling tools still ends. It returns how many.
func (s *Service) Sweep(ctx context.Context, q *db.Queries) (int64, error) {
	ended, err := q.SweepOverdueTasks(ctx, s.clock.Now())
	if err != nil {
		return 0, err
	}
	for _, t := range ended {
		if err := s.Record(ctx, q, Entry{AgentID: t.AgentID, TaskID: &t.ID, Kind: KindTask,
			Input: map[string]any{"event": StatusLimitReached, "limit": "time"}, Output: map[string]any{"status": StatusLimitReached}}); err != nil {
			return int64(len(ended)), err
		}
	}
	return int64(len(ended)), nil
}

// Entry is one activity row before it is redacted.
type Entry struct {
	AgentID uuid.UUID
	TaskID  *uuid.UUID
	Kind    string
	Tool    string
	Input   any
	Output  any
}

// Record writes one activity row; see the package-level Record.
func (s *Service) Record(ctx context.Context, q *db.Queries, e Entry) error { return Record(ctx, q, e) }

// Record writes one activity row. It is the only way rows are written, and both input and output pass Redact. The
// package function serves a caller with no Service, such as the purchase events.
func Record(ctx context.Context, q *db.Queries, e Entry) error {
	in, err := jsonObject(e.Input)
	if err != nil {
		return err
	}
	out, err := jsonObject(e.Output)
	if err != nil {
		return err
	}
	_, err = q.InsertActivity(ctx, db.InsertActivityParams{AgentID: e.AgentID, TaskID: e.TaskID, Kind: e.Kind, Tool: e.Tool, Input: Redact(in), Output: Redact(out)})
	return err
}

func jsonObject(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return []byte("{}"), err
	}
	return b, nil
}

// event records a change to a task as a task row.
func (s *Service) event(ctx context.Context, q *db.Queries, t db.Task, name string, detail map[string]any) error {
	in := map[string]any{"event": name}
	maps.Copy(in, detail)
	return s.Record(ctx, q, Entry{AgentID: t.AgentID, TaskID: &t.ID, Kind: KindTask, Input: in,
		Output: map[string]any{"status": t.Status, "steps": t.Steps, "cost_micro": t.CostMicro}})
}

func (s *Service) end(ctx context.Context, q *db.Queries, id uuid.UUID, status, summary string) (db.Task, error) {
	t, err := q.EndOpenTask(ctx, db.EndOpenTaskParams{Status: status, Summary: summary, Now: s.clock.Now(), ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Task{}, ErrNotOpen
	}
	return t, err
}

func createParams(agentID uuid.UUID, prompt, brain, status string, started *time.Time, l Limits) db.CreateTaskParams {
	return db.CreateTaskParams{
		AgentID: agentID, Prompt: prompt, Brain: brain, Status: status, StartedAt: started,
		MaxSteps: l.Steps, MaxSeconds: int32(l.Duration / time.Second), MaxCostMicro: l.CostMicro, //nolint:gosec // config caps it at a day
	}
}

func open(status string) bool { return status == StatusQueued || status == StatusRunning }

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
