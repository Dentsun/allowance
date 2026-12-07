package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/tasks"
)

const (
	maxReportCostMicro = 1_000_000_000_000 // keeps cost_micro + a report far from bigint overflow
	maxReportNoteChars = 500
)

// runnerAuth answers 401 unless the bearer token is a live agent's key, the same 401 for every bad key. The agent's
// owner goes where idempotency reads it, and the Idempotency-Key is namespaced by the agent: idempotency rows are keyed
// by owner, so two agents of one owner sending the same key and body would otherwise get each other's reply. A key that
// would not pass idempotency's check is left as it is, so it still gets that check's 400.
func runnerAuth(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
				writeUnauthorized(w)
				return
			}
			agent, err := agents.Authenticate(r.Context(), db.New(pool), token)
			if errors.Is(err, agents.ErrInvalidKey) {
				writeUnauthorized(w)
				return
			}
			if err != nil {
				writeInternal(w, r, "runner: authenticate agent key", err)
				return
			}
			// A namespaced key over 255 characters then fails idempotency's check, as a 219-character key should.
			if key := r.Header.Get("Idempotency-Key"); validIdempotencyKey(key) {
				r.Header.Set("Idempotency-Key", agent.ID.String()+":"+key)
			}
			ctx := context.WithValue(context.WithValue(r.Context(), ownerKey, agent.OwnerID), agentKey, agent)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func agentFrom(ctx context.Context) db.Agent {
	a, _ := ctx.Value(agentKey).(db.Agent)
	return a
}

// claimTask moves the agent's queued task to running for a runner. 404 when nothing is queued.
func (s *server) claimTask(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !decodeJSON(w, r, &in) {
		return
	}
	t, err := s.tasks.Claim(r.Context(), s.q(r), agentFrom(r.Context()).ID)
	switch {
	case errors.Is(err, tasks.ErrNotFound):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case err != nil:
		writeInternal(w, r, "claim task", err)
	default:
		writeJSON(w, http.StatusOK, taskBody(t))
	}
}

type stepReport struct {
	CostMicro int64  `json:"cost_micro"`
	Note      string `json:"note"`
}

// reportStep adds a runner's model cost to its running task. A report that reaches the cap ends the task and still
// answers 200 with status limit_reached, which is the runner's signal to stop; a report on an ended task is 409.
func (s *server) reportStep(w http.ResponseWriter, r *http.Request) {
	taskID, err := uuid.Parse(chi.URLParam(r, "task"))
	if err != nil {
		writeError(w, http.StatusNotFound, reasonNotFound)
		return
	}
	var in stepReport
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.CostMicro < 0 || in.CostMicro > maxReportCostMicro || utf8.RuneCountInString(in.Note) > maxReportNoteChars {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	t, err := s.tasks.ReportCost(r.Context(), s.q(r), agentFrom(r.Context()).ID, taskID, in.CostMicro, in.Note)
	switch {
	case errors.Is(err, tasks.ErrNotFound):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case errors.Is(err, tasks.ErrNotOpen):
		writeError(w, http.StatusConflict, reasonTaskNotOpen)
	case err != nil:
		writeInternal(w, r, "report task cost", err)
	default:
		writeJSON(w, http.StatusOK, taskBody(t))
	}
}
