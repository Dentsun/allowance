//go:build integration

package mcp

import (
	"context"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/ratelimit"
)

func TestAgentRate_Refused_WritesNoActivityRow(t *testing.T) {
	// The limiter's clock never moves, so the burst is all the agent gets.
	r := newRigLimited(t, ratelimit.New(1, 6, clock.NewFake(time.Now())))
	a, key := r.agent(agentOpts{})
	s := connect(t, r.srv.URL, key)
	passed, refused := 0, 0
	for range 10 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := s.CallTool(ctx, &sdk.CallToolParams{Name: "get_budget", Arguments: map[string]any{}})
		cancel()
		if err != nil {
			refused++
		} else {
			passed++
		}
	}
	if passed == 0 || refused == 0 {
		t.Fatalf("%d calls passed and %d were refused, want some of each", passed, refused)
	}
	if n := r.count(`select count(*) from activity where agent_id = $1`, a.ID); n != passed {
		t.Errorf("%d activity rows for %d calls that passed, want one each and none for a refusal", n, passed)
	}
	_, otherKey := r.agent(agentOpts{})
	if res := call(t, connect(t, r.srv.URL, otherKey), "get_budget", map[string]any{}); res.IsError {
		t.Errorf("another agent was refused after the first spent its burst: %s", text(res))
	}
}
