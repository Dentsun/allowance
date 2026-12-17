// Package brain is the LLM runner: it claims an agent's task, lets a Model pick tool calls on the gateway's MCP
// endpoint and on seller MCP servers, and reports each turn's cost to the gateway (ADR 0042).
package brain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
)

// Model is one language model. history starts with a system message; a model returns its reply and the tokens
// the turn used. Implementations never put a key or a provider's error text in an error.
type Model interface {
	Turn(ctx context.Context, history []Message, tools []Tool) (Reply, Usage, error)
}

// Roles of a Message.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Message is one entry of the history. An assistant message carries Raw, the provider's own copy of the reply, so
// a provider can send back what it needs verbatim (Anthropic thinking blocks must return unmodified).
type Message struct {
	Role    string
	Text    string
	Calls   []ToolCall   // assistant: the tool calls it made
	Results []ToolResult // user: the results of the previous assistant message's calls
	Raw     any
}

// Tool is a tool offered to the model. Schema is the JSON Schema of its arguments.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]any
}

// ToolCall is the model's request to run one tool. Args is the model's JSON, untrusted.
type ToolCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

// ToolResult answers one ToolCall.
type ToolResult struct {
	CallID  string
	Text    string
	IsError bool
}

// Stop says why a turn ended.
type Stop string

// Reasons a turn ends.
const (
	StopEnd       Stop = "end"        // the model finished its answer
	StopToolUse   Stop = "tool_use"   // the model wants tool results
	StopMaxTokens Stop = "max_tokens" // cut off: any tool call in the reply may be incomplete
	StopRefusal   Stop = "refusal"    // the provider declined to answer
)

// Reply is the model's answer for one turn. Raw is the provider's copy, kept in the history.
type Reply struct {
	Text  string
	Calls []ToolCall
	Stop  Stop
	Raw   any
}

// Usage is what a turn consumed. Input counts every input token, cached or not. Unknown means the provider reported
// no token counts for the turn.
type Usage struct {
	InputTokens, OutputTokens int64
	Unknown                   bool
}

// Errors a Model returns. Their text is fixed and safe to print.
var (
	ErrKeyRejected = errors.New("the model provider rejected the API key")
	ErrModelAPI    = errors.New("the model provider could not answer")
)

// Price is a model's price in micro-dollars per million tokens ($2 per million is 2_000_000).
type Price struct{ InputMicroPerMTok, OutputMicroPerMTok int64 }

// ErrUnpriced means no price is known for the model, so its cost cannot be bounded.
var ErrUnpriced = errors.New("the model has no price in the table")

// prices is checked by hand against Anthropic's pricing page (https://platform.claude.com/docs/en/about-claude/pricing)
// when a model is added. claude-sonnet-5-5: $2 input and $10 output per million tokens, checked 2026-12-06.
var prices = map[string]Price{
	"claude-sonnet-5-5": {InputMicroPerMTok: 2_000_000, OutputMicroPerMTok: 10_000_000},
}

// PriceOf returns the model's price, or ErrUnpriced.
func PriceOf(model string) (Price, error) {
	p, ok := prices[model]
	if !ok {
		return Price{}, fmt.Errorf("%w: %q", ErrUnpriced, model)
	}
	return p, nil
}

// Cost is the price of a turn in micros, rounded up so a sum of costs is never below the real bill.
// shortcut: cache writes are priced at the base input rate (the API bills 1.25x) because the runner never sets
// cache_control; add a multiplier before turning caching on.
func (p Price) Cost(u Usage) int64 {
	return ceilDiv(u.InputTokens*p.InputMicroPerMTok, 1_000_000) + ceilDiv(u.OutputTokens*p.OutputMicroPerMTok, 1_000_000)
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

// Secret is a credential that prints as [redacted] however it is formatted or logged.
type Secret string

// String implements fmt.Stringer.
func (Secret) String() string { return "[redacted]" }

// GoString implements fmt.GoStringer.
func (Secret) GoString() string { return "[redacted]" }

// LogValue implements slog.LogValuer.
func (Secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }
