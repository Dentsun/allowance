package mcp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
)

const agentExtra = "agent"

// verifyKey turns a presented agent key into the agent. Every kind of bad key is the same 401; a database fault is
// a 500 with a fixed sentence, because the SDK prints the error text it is given.
func verifyKey(pool *pgxpool.Pool) auth.TokenVerifier {
	return func(ctx context.Context, key string, _ *http.Request) (*auth.TokenInfo, error) {
		agent, err := agents.Authenticate(ctx, db.New(pool), key)
		if errors.Is(err, agents.ErrInvalidKey) {
			return nil, auth.ErrInvalidToken
		}
		if err != nil {
			slog.ErrorContext(ctx, "mcp: authenticate agent key", "error", err)
			return nil, errors.New("authentication is unavailable")
		}
		return &auth.TokenInfo{UserID: agent.ID.String(), Extra: map[string]any{agentExtra: agent}}, nil
	}
}

// agentFrom returns the agent the middleware authenticated for this call.
func agentFrom(req *sdk.CallToolRequest) (db.Agent, bool) {
	extra := req.GetExtra()
	if extra == nil {
		return db.Agent{}, false
	}
	return agentOf(extra.TokenInfo)
}

// agentOf returns the agent verifyKey put in the token info.
func agentOf(info *auth.TokenInfo) (db.Agent, bool) {
	if info == nil {
		return db.Agent{}, false
	}
	agent, ok := info.Extra[agentExtra].(db.Agent)
	return agent, ok
}
