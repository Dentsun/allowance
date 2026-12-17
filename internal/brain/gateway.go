package brain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

// Errors of the runner routes. Their text is fixed: nothing from a reply body reaches an error.
var (
	ErrNoTask    = errors.New("the agent has no queued task: ask the owner to queue one")
	ErrAgentKey  = errors.New("the gateway did not accept the agent key")
	ErrTaskEnded = errors.New("the gateway says the task is no longer running")
	errGateway   = errors.New("the gateway could not answer the runner")
)

// runnerRoutes talks to /runner/tasks with the agent key as the bearer token (ADR 0049).
type runnerRoutes struct {
	base   string
	key    Secret
	client *http.Client
}

func (g runnerRoutes) post(ctx context.Context, path, idemKey string, in, out any) (int, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+string(g.key))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idemKey)
	resp, err := g.client.Do(req) //nolint:gosec // the operator names the gateway
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// purchaseState is what GET /runner/purchases/{id} answers (ADR 0104).
type purchaseState struct {
	Status    string     `json:"status"`
	ConfirmBy *time.Time `json:"confirm_by"`
}

// purchase reads one of the agent's purchases. It takes no step and reports no cost. Any failure is errGateway.
func (g runnerRoutes) purchase(ctx context.Context, id uuid.UUID) (purchaseState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"/runner/purchases/"+id.String(), nil)
	if err != nil {
		return purchaseState{}, errGateway
	}
	req.Header.Set("Authorization", "Bearer "+string(g.key))
	resp, err := g.client.Do(req) //nolint:gosec // the operator names the gateway
	if err != nil {
		return purchaseState{}, errGateway
	}
	defer func() { _ = resp.Body.Close() }()
	var p purchaseState
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&p) != nil {
		return purchaseState{}, errGateway
	}
	return p, nil
}

// claim moves the agent's queued task to running.
func (g runnerRoutes) claim(ctx context.Context) (api.Task, error) {
	var t api.Task
	status, err := g.post(ctx, "/runner/tasks/claim", uuid.NewString(), struct{}{}, &t)
	switch {
	case err != nil:
		return api.Task{}, errGateway
	case status == http.StatusNotFound:
		return api.Task{}, ErrNoTask
	case status == http.StatusUnauthorized:
		return api.Task{}, ErrAgentKey
	case status != http.StatusOK:
		return api.Task{}, fmt.Errorf("%w: it answered %d to the claim", errGateway, status)
	}
	return t, nil
}

// report adds one turn's cost to the task. The key is fixed per task and turn, so a resent report never counts
// twice. It returns the task's status; a 409 (the task is not running) is ErrTaskEnded.
func (g runnerRoutes) report(ctx context.Context, task uuid.UUID, turn int, costMicro int64, note string) (api.TaskStatus, error) {
	path := "/runner/tasks/" + task.String() + "/steps"
	key := fmt.Sprintf("%s:turn-%d", task, turn)
	in := struct {
		CostMicro int64  `json:"cost_micro"`
		Note      string `json:"note"`
	}{costMicro, note}
	var lastStatus int
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		var t api.Task
		status, err := g.post(ctx, path, key, in, &t)
		lastStatus = status
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err != nil || status >= 500:
			continue
		case status == http.StatusOK:
			return t.Status, nil
		case status == http.StatusConflict:
			return "", ErrTaskEnded
		case status == http.StatusUnauthorized:
			return "", ErrAgentKey
		default:
			return "", fmt.Errorf("%w: it answered %d to the cost report", errGateway, status)
		}
	}
	return "", fmt.Errorf("%w: it answered %d to the cost report", errGateway, lastStatus)
}

func trimSlash(s string) string { return strings.TrimRight(s, "/") }
