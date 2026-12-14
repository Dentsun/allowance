//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/money"
)

// callTool calls one MCP tool and decodes its structured result into out; a tool error fails the test.
func callTool(t *testing.T, s *sdk.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s: %v, %v", name, res, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func walletAvailable(t *testing.T, s *sdk.ClientSession) int64 {
	t.Helper()
	var budget struct{ Wallet struct{ Available string } }
	callTool(t, s, "get_budget", nil, &budget)
	micros, err := money.Parse(budget.Wallet.Available)
	if err != nil {
		t.Fatalf("get_budget available %q: %v", budget.Wallet.Available, err)
	}
	return micros
}
