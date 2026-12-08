package brain

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// DefaultModel is the model the runner uses unless told otherwise (ADR 0042).
const DefaultModel = "claude-sonnet-5-5"

// Anthropic is the Messages API behind the Model interface, through the official Go SDK. tool_choice stays auto
// (forced tool use is a 400 on Sonnet 5.5) and thinking stays at the model's default, adaptive.
type Anthropic struct {
	client    anthropic.Client
	model     string
	maxTokens int64
}

// NewAnthropic returns the provider. The SDK retries 429 and 5xx twice by itself. opts come last, so a test can
// point the client at an httptest server.
func NewAnthropic(key Secret, model string, maxTokens int64, opts ...option.RequestOption) *Anthropic {
	// The base URL is set here so an ANTHROPIC_BASE_URL in the environment cannot redirect the key.
	base := []option.RequestOption{option.WithBaseURL("https://api.anthropic.com"), option.WithAPIKey(string(key))}
	return &Anthropic{client: anthropic.NewClient(append(base, opts...)...), model: model, maxTokens: maxTokens}
}

// Turn implements Model.
func (a *Anthropic) Turn(ctx context.Context, history []Message, tools []Tool) (Reply, Usage, error) {
	params := anthropic.MessageNewParams{Model: a.model, MaxTokens: a.maxTokens}
	for _, m := range history {
		switch {
		case m.Role == RoleSystem:
			params.System = append(params.System, anthropic.TextBlockParam{Text: m.Text})
		case m.Role == RoleAssistant:
			raw, ok := m.Raw.(anthropic.MessageParam)
			if !ok {
				return Reply{}, Usage{}, errors.New("brain: an assistant message lacks the provider's own copy")
			}
			params.Messages = append(params.Messages, raw)
		case len(m.Results) > 0:
			blocks := make([]anthropic.ContentBlockParamUnion, len(m.Results))
			for i, r := range m.Results {
				blocks[i] = anthropic.NewToolResultBlock(r.CallID, r.Text, r.IsError)
			}
			params.Messages = append(params.Messages, anthropic.NewUserMessage(blocks...))
		default:
			params.Messages = append(params.Messages, anthropic.NewUserMessage(anthropic.NewTextBlock(m.Text)))
		}
	}
	for _, t := range tools {
		tp := anthropic.ToolParam{Name: t.Name, Description: anthropic.String(t.Description), InputSchema: inputSchema(t.Schema)}
		params.Tools = append(params.Tools, anthropic.ToolUnionParam{OfTool: &tp})
	}

	msg, err := a.client.Messages.New(ctx, params)
	if err != nil {
		return Reply{}, Usage{}, mapError(ctx, err)
	}
	reply := Reply{Raw: msg.ToParam()}
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.TextBlock:
			reply.Text += b.Text
		case anthropic.ToolUseBlock:
			reply.Calls = append(reply.Calls, ToolCall{ID: b.ID, Name: b.Name, Args: b.Input})
		}
	}
	switch msg.StopReason {
	case anthropic.StopReasonToolUse:
		reply.Stop = StopToolUse
	case anthropic.StopReasonMaxTokens:
		reply.Stop = StopMaxTokens
	case anthropic.StopReasonRefusal:
		reply.Stop = StopRefusal
	default:
		reply.Stop = StopEnd
	}
	u := msg.Usage
	return reply, Usage{InputTokens: u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens, OutputTokens: u.OutputTokens}, nil
}

// inputSchema splits a JSON Schema into the SDK's typed fields and keeps every other keyword as it is.
func inputSchema(schema map[string]any) anthropic.ToolInputSchemaParam {
	s := anthropic.ToolInputSchemaParam{Properties: schema["properties"], ExtraFields: map[string]any{}}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if name, ok := r.(string); ok {
				s.Required = append(s.Required, name)
			}
		}
	}
	for k, v := range schema {
		if k != "type" && k != "properties" && k != "required" {
			s.ExtraFields[k] = v
		}
	}
	return s
}

// mapError turns the SDK's error into a fixed sentence: its text can echo the request and the provider's reply.
func mapError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden {
			return ErrKeyRejected
		}
		return fmt.Errorf("%w (status %d)", ErrModelAPI, apiErr.StatusCode)
	}
	return ErrModelAPI
}
