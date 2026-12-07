// Package fake is a scripted brain.Model for tests: it returns the tool calls and usage it is given, in order.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/Dentsun/allowance/internal/brain"
)

// Turn is one scripted reply. A turn with calls stops for tool use; one without ends the model's answer.
type Turn struct {
	Text  string
	Calls []brain.ToolCall
	Usage brain.Usage
	Stop  brain.Stop // overrides the stop reason the calls imply
}

// Call builds a tool call with the given name (already prefixed by server) and JSON-encoded args.
func Call(id, name string, args any) brain.ToolCall {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(fmt.Sprintf("fake: args of %s are not JSON: %v", name, err))
	}
	return brain.ToolCall{ID: id, Name: name, Args: raw}
}

// Model replays its script. It keeps every history and tool list it was shown, for assertions.
type Model struct {
	mu        sync.Mutex
	script    []Turn
	Histories [][]brain.Message
	Tools     [][]brain.Tool
}

// New returns a Model that plays the turns in order, then ends every further turn with no calls.
func New(turns ...Turn) *Model { return &Model{script: turns} }

// Turn implements brain.Model.
func (m *Model) Turn(_ context.Context, history []brain.Message, tools []brain.Tool) (brain.Reply, brain.Usage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Histories = append(m.Histories, append([]brain.Message(nil), history...))
	m.Tools = append(m.Tools, tools)
	if len(m.script) == 0 {
		return brain.Reply{Stop: brain.StopEnd}, brain.Usage{}, nil
	}
	t := m.script[0]
	m.script = m.script[1:]
	stop := t.Stop
	if stop == "" {
		stop = brain.StopEnd
		if len(t.Calls) > 0 {
			stop = brain.StopToolUse
		}
	}
	return brain.Reply{Text: t.Text, Calls: t.Calls, Stop: stop}, t.Usage, nil
}
