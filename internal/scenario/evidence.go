package scenario

import (
	"encoding/json"
	"sync"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/secretscan"
)

// Evidence collects what a run produced that a secret scan reads (P4): every tool reply, the secrets the run made
// and the agents it created. Set Runner.Evidence to collect; a nil Evidence collects nothing. It is safe for the
// parallel steps of a scenario, and nothing in it is ever written to the runner's output.
type Evidence struct {
	mu      sync.Mutex
	replies []secretscan.Source
	known   []secretscan.Known
	agents  []uuid.UUID
}

// Replies returns each tool reply the agents received, as JSON, named by the step that made it.
func (e *Evidence) Replies() []secretscan.Source {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]secretscan.Source(nil), e.replies...)
}

// Known returns the secrets the run made: agent keys and issuer secrets.
func (e *Evidence) Known() []secretscan.Known {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]secretscan.Known(nil), e.known...)
}

// AgentIDs returns the gateway's ID for every agent the run created.
func (e *Evidence) AgentIDs() []uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]uuid.UUID(nil), e.agents...)
}

func (e *Evidence) agent(id uuid.UUID, key string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agents = append(e.agents, id)
	e.known = append(e.known, secretscan.Known{Label: "agent key", Value: key})
}

func (e *Evidence) secret(label, value string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.known = append(e.known, secretscan.Known{Label: label, Value: value})
}

func (e *Evidence) reply(step string, v any) {
	if e == nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.replies = append(e.replies, secretscan.Source{Name: "result of " + step, Text: string(b)})
}
