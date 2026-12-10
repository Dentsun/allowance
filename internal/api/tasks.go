package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/tasks"
)

const (
	maxPromptChars       = 4000
	defaultTaskLimit     = 50
	maxTaskLimit         = 100
	defaultActivityLimit = 50
	maxActivityLimit     = 200
	streamBatch          = 100
	// streamWindowMillis covers a row whose short transaction commits after a newer row was sent (ADR 0069).
	streamWindowMillis = 2000
	// A stream ends after this long and EventSource reconnects with Last-Event-ID, so no stream outlives its owner
	// token by more than this.
	streamLifetime = 5 * time.Minute
)

func taskBody(t db.Task, spent []TaskSpend) Task {
	if spent == nil {
		spent = []TaskSpend{}
	}
	return Task{
		Id: t.ID, AgentId: t.AgentID, Prompt: t.Prompt, Brain: TaskBrain(t.Brain), Status: TaskStatus(t.Status), Steps: t.Steps,
		MaxSteps: t.MaxSteps, MaxSeconds: t.MaxSeconds, Cost: money.Format(t.CostMicro), MaxCost: money.Format(t.MaxCostMicro), Spent: spent,
		Summary: t.Summary, CreatedAt: t.CreatedAt.UTC(), StartedAt: utcOrNil(t.StartedAt), EndedAt: utcOrNil(t.EndedAt),
	}
}

// spentByTask sums what each task paid, in one query. A task that bought nothing has no entry.
func spentByTask(ctx context.Context, q *db.Queries, agent uuid.UUID, ts ...db.Task) (map[uuid.UUID][]TaskSpend, error) {
	ids := make([]uuid.UUID, len(ts))
	for i, t := range ts {
		ids[i] = t.ID
	}
	rows, err := q.SumTaskSpend(ctx, db.SumTaskSpendParams{AgentID: agent, TaskIds: ids})
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID][]TaskSpend{}
	for _, r := range rows {
		if r.TaskID != nil {
			out[*r.TaskID] = append(out[*r.TaskID], TaskSpend{Amount: money.Format(r.TotalMicro), Currency: r.Currency})
		}
	}
	return out, nil
}

// writeTask answers with the task and what it has spent.
func (s *server) writeTask(w http.ResponseWriter, r *http.Request, status int, t db.Task) {
	spent, err := spentByTask(r.Context(), s.q(r), t.AgentID, t)
	if err != nil {
		writeInternal(w, r, "sum task spend", err)
		return
	}
	writeJSON(w, status, taskBody(t, spent[t.ID]))
}

func utcOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func activityBody(a db.Activity) Activity {
	return Activity{Id: a.ID, TaskId: a.TaskID, Kind: ActivityKind(a.Kind), Tool: a.Tool, Input: json.RawMessage(a.Input), Output: json.RawMessage(a.Output), CreatedAt: a.CreatedAt.UTC()}
}

// taskLimits reads the optional limits of a new task. Each is from 1 to the gateway's maximum, which is also the
// default. It reports false when one is out of range.
func (s *server) taskLimits(in TaskCreate) (tasks.Limits, bool) {
	most := s.tasks.Defaults()
	l := most
	if in.MaxSteps != nil {
		if *in.MaxSteps < 1 || *in.MaxSteps > most.Steps {
			return l, false
		}
		l.Steps = *in.MaxSteps
	}
	if in.MaxSeconds != nil {
		if *in.MaxSeconds < 1 || time.Duration(*in.MaxSeconds)*time.Second > most.Duration {
			return l, false
		}
		l.Duration = time.Duration(*in.MaxSeconds) * time.Second
	}
	if in.MaxCost != nil {
		c, err := money.Parse(*in.MaxCost)
		if err != nil || c <= 0 || c > most.CostMicro {
			return l, false
		}
		l.CostMicro = c
	}
	return l, true
}

// CreateTask queues a task for one of the owner's agents.
func (s *server) CreateTask(w http.ResponseWriter, r *http.Request, id Id, _ CreateTaskParams) {
	var in TaskCreate
	if !decodeJSON(w, r, &in) {
		return
	}
	brain := tasks.BrainLLM
	if in.Brain != nil {
		brain = string(*in.Brain)
	}
	limits, limitsOK := s.taskLimits(in)
	n := utf8.RuneCountInString(in.Prompt)
	validBrain := brain == tasks.BrainLLM || brain == tasks.BrainScript || brain == tasks.BrainOutside
	if !limitsOK || !validBrain || n < 1 || n > maxPromptChars {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	// The lock orders this against a concurrent close of the agent.
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	if agent.Status == agents.StatusClosed {
		writeError(w, http.StatusConflict, reasonAgentClosed)
		return
	}
	t, err := s.tasks.Create(r.Context(), q, agent.ID, in.Prompt, brain, limits)
	switch {
	case errors.Is(err, tasks.ErrOpen):
		writeError(w, http.StatusConflict, reasonTaskOpen)
	case err != nil:
		writeInternal(w, r, "create task", err)
	default:
		s.writeTask(w, r, http.StatusCreated, t)
	}
}

// ListTasks returns one of the owner's agents' tasks, newest first.
func (s *server) ListTasks(w http.ResponseWriter, r *http.Request, id Id, params ListTasksParams) {
	limit, ok := limitParam(params.Limit, defaultTaskLimit, maxTaskLimit)
	if !ok {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	rows, err := s.q(r).ListTasksForOwner(r.Context(), db.ListTasksForOwnerParams{AgentID: id, OwnerID: owner, Limit: limit})
	if err != nil {
		writeInternal(w, r, "list tasks", err)
		return
	}
	spent, err := spentByTask(r.Context(), s.q(r), id, rows...)
	if err != nil {
		writeInternal(w, r, "sum task spend", err)
		return
	}
	out := make([]Task, 0, len(rows))
	for _, t := range rows {
		out = append(out, taskBody(t, spent[t.ID]))
	}
	writeJSON(w, http.StatusOK, out)
}

// GetTask returns one task of one of the owner's agents.
func (s *server) GetTask(w http.ResponseWriter, r *http.Request, id Id, task TaskId) {
	t, ok := s.ownedTask(w, r, id, task)
	if ok {
		s.writeTask(w, r, http.StatusOK, t)
	}
}

// StopTask ends an open task as stopped.
func (s *server) StopTask(w http.ResponseWriter, r *http.Request, id Id, task TaskId, _ StopTaskParams) {
	t, ok := s.ownedTask(w, r, id, task)
	if !ok {
		return
	}
	stopped, err := s.tasks.Stop(r.Context(), s.q(r), t)
	switch {
	case errors.Is(err, tasks.ErrNotOpen):
		writeError(w, http.StatusConflict, reasonTaskNotOpen)
	case err != nil:
		writeInternal(w, r, "stop task", err)
	default:
		s.writeTask(w, r, http.StatusOK, stopped)
	}
}

// ownedTask reads a task by the agent in the path and the owner, so another agent's task is a 404 too.
func (s *server) ownedTask(w http.ResponseWriter, r *http.Request, agent, task uuid.UUID) (db.Task, bool) {
	owner, _ := ownerFrom(r.Context())
	t, err := s.q(r).GetTaskForOwner(r.Context(), db.GetTaskForOwnerParams{ID: task, AgentID: agent, OwnerID: owner})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case err != nil:
		writeInternal(w, r, "read task", err)
	default:
		return t, true
	}
	return db.Task{}, false
}

// ListActivity returns one of the owner's agents' activity, newest first.
func (s *server) ListActivity(w http.ResponseWriter, r *http.Request, id Id, params ListActivityParams) {
	limit, ok := limitParam(params.Limit, defaultActivityLimit, maxActivityLimit)
	if !ok {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	rows, err := s.q(r).ListActivityForOwner(r.Context(), db.ListActivityForOwnerParams{AgentID: id, OwnerID: owner, Limit: limit})
	if err != nil {
		writeInternal(w, r, "list activity", err)
		return
	}
	out := make([]Activity, 0, len(rows))
	for _, a := range rows {
		out = append(out, activityBody(a))
	}
	writeJSON(w, http.StatusOK, out)
}

// uuidv7Millis returns the Unix millisecond timestamp held in a uuidv7's first 48 bits.
func uuidv7Millis(id uuid.UUID) uint64 {
	var b [8]byte
	copy(b[2:], id[:6])
	return binary.BigEndian.Uint64(b[:])
}

// windowStart returns the smallest uuidv7 of the millisecond streamWindowMillis before id's.
func windowStart(id uuid.UUID) uuid.UUID {
	var b [8]byte
	if ms := uuidv7Millis(id); ms > streamWindowMillis {
		binary.BigEndian.PutUint64(b[:], ms-streamWindowMillis)
	}
	var out uuid.UUID
	copy(out[:6], b[2:])
	return out
}

// laterID returns whichever of a and b sorts last, as Postgres orders uuids.
func laterID(a, b uuid.UUID) uuid.UUID {
	if bytes.Compare(a[:], b[:]) > 0 {
		return a
	}
	return b
}

// StreamActivity sends the agent's new activity rows as server-sent events, polling by ID cursor (ADR 0041). Each poll
// borrows a pool connection only for its queries. The stream ends when the client leaves, the gateway shuts down or
// streamLifetime passes.
//
// uuidv7 order is not commit order: a row can commit after a newer one was sent. So each poll re-reads from
// streamWindowMillis before the newest sent row and skips the IDs it already sent (ADR 0069). Rows at or before the
// client's starting point are never sent. Only a row newer than every row sent carries an event id, so Last-Event-ID
// always resumes after the newest row sent.
func (s *server) StreamActivity(w http.ResponseWriter, r *http.Request, id Id, params StreamActivityParams) {
	ctx := r.Context()
	owner, _ := ownerFrom(ctx)
	q := db.New(s.pool)
	var cursor uuid.UUID
	switch {
	case params.LastEventID != nil:
		cursor = *params.LastEventID
	case params.After != nil:
		cursor = *params.After
	default:
		newest, err := q.ListActivityForOwner(ctx, db.ListActivityForOwnerParams{AgentID: id, OwnerID: owner, Limit: 1})
		if err != nil {
			writeInternal(w, r, "stream activity: starting point", err)
			return
		}
		if len(newest) > 0 {
			cursor = newest[0].ID
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if _, err := io.WriteString(w, "retry: 1000\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	lifetime := time.NewTimer(streamLifetime)
	defer lifetime.Stop()
	poll := time.NewTicker(s.activityPoll)
	defer poll.Stop()
	floor, newest := cursor, cursor
	sent := map[uuid.UUID]struct{}{}
	for {
		wrote := false
		// Pages on only while a page is all rows already sent, so a window holding more than streamBatch of them still
		// moves on and each poll sends at most streamBatch rows.
		for after := laterID(windowStart(newest), floor); !wrote; {
			rows, err := q.ListActivityAfter(ctx, db.ListActivityAfterParams{AgentID: id, OwnerID: owner, Limit: streamBatch, After: after})
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "stream activity", "error", err)
				}
				return
			}
			for _, a := range rows {
				after = a.ID
				if _, dup := sent[a.ID]; dup {
					continue
				}
				data, err := json.Marshal(activityBody(a))
				if err != nil {
					slog.ErrorContext(ctx, "stream activity", "error", err)
					return
				}
				// A late row carries no event id, so the client's Last-Event-ID stays the newest row sent.
				eventID := ""
				if bytes.Compare(a.ID[:], newest[:]) > 0 {
					eventID = "id: " + a.ID.String() + "\n"
					newest = a.ID
				}
				if _, err := fmt.Fprintf(w, "%sevent: activity\ndata: %s\n\n", eventID, data); err != nil {
					return
				}
				sent[a.ID] = struct{}{}
				wrote = true
			}
			if len(rows) < streamBatch {
				break
			}
		}
		if wrote && rc.Flush() != nil {
			return
		}
		start := windowStart(newest)
		for sentID := range sent {
			if bytes.Compare(sentID[:], start[:]) <= 0 {
				delete(sent, sentID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-lifetime.C:
			return
		case <-poll.C:
		}
	}
}

// limitParam reads an optional limit query parameter, from 1 to most.
func limitParam(p *int, def, most int) (int32, bool) {
	limit := def
	if p != nil {
		limit = *p
	}
	return int32(limit), limit >= 1 && limit <= most //nolint:gosec // checked to be 1 to most
}
