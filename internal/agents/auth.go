package agents

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/db"
)

// ErrInvalidKey means the key is malformed, unknown, rotated away or belongs to a closed agent.
var ErrInvalidKey = errors.New("agents: invalid key")

// Authenticate returns the agent a presented key belongs to. A closed agent's key stops working at once.
// Frozen and expired agents still authenticate: their payments decline later with a reason the agent can read.
func Authenticate(ctx context.Context, q *db.Queries, presented string) (db.Agent, error) {
	hash, ok := HashKey(presented)
	if !ok {
		return db.Agent{}, ErrInvalidKey
	}
	agent, err := q.GetAgentByKeyHash(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Agent{}, ErrInvalidKey
	}
	if err != nil {
		return db.Agent{}, fmt.Errorf("agents: look up key: %w", err)
	}
	if agent.Status == StatusClosed {
		return db.Agent{}, ErrInvalidKey
	}
	return agent, nil
}
