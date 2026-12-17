package brain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// maxReplyBytes bounds a Chat Completions reply the adapter reads.
const maxReplyBytes = 4 << 20

// OpenAI is the Chat Completions format behind the Model interface (ADR 0103), spoken by OpenAI, OpenRouter, Gemini's
// compatible endpoint and local model servers. It uses the standard library's HTTP client; tool_choice stays auto.
type OpenAI struct {
	key       Secret
	url       string
	model     string
	maxTokens int64
	client    *http.Client
}

// NewOpenAI returns the adapter. base is the API's base URL with its version, such as https://api.openai.com/v1; an
// empty key sends no Authorization header (a local model server).
func NewOpenAI(key Secret, base, model string, maxTokens int64) *OpenAI {
	return &OpenAI{key: key, url: trimSlash(base) + "/chat/completions", model: model, maxTokens: maxTokens, client: &http.Client{
		// A redirect could move the key and the conversation to another address: it ends the turn instead.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// String implements fmt.Stringer: fmt prints an unexported Secret field raw, so the adapter prints without it.
func (o *OpenAI) String() string { return "openai model " + o.model }

// GoString implements fmt.GoStringer for the same reason.
func (o *OpenAI) GoString() string { return o.String() }

type chatMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string          `json:"finish_reason"`
		Message      json.RawMessage `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

type chatReplyMessage struct {
	Content   *string `json:"content"`
	ToolCalls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// Turn implements Model.
func (o *OpenAI) Turn(ctx context.Context, history []Message, tools []Tool) (Reply, Usage, error) {
	var msgs []any
	for _, m := range history {
		switch {
		case m.Role == RoleAssistant:
			raw, ok := m.Raw.(json.RawMessage)
			if !ok {
				return Reply{}, Usage{}, errors.New("brain: an assistant message lacks the provider's own copy")
			}
			msgs = append(msgs, raw)
		case len(m.Results) > 0:
			for _, r := range m.Results {
				text := r.Text
				if r.IsError {
					text = "Error: " + text // the format has no error flag on a tool result
				}
				msgs = append(msgs, chatMessage{Role: "tool", Content: text, ToolCallID: r.CallID})
			}
		default:
			msgs = append(msgs, chatMessage{Role: m.Role, Content: m.Text})
		}
	}
	body := map[string]any{"model": o.model, "messages": msgs, "max_completion_tokens": o.maxTokens}
	if len(tools) > 0 {
		ts := make([]chatTool, len(tools))
		for i, t := range tools {
			ts[i] = chatTool{Type: "function", Function: chatFunction{Name: t.Name, Description: t.Description, Parameters: t.Schema}}
		}
		body["tools"] = ts
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Reply{}, Usage{}, ErrModelAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url, bytes.NewReader(raw))
	if err != nil {
		return Reply{}, Usage{}, ErrModelAPI
	}
	req.Header.Set("Content-Type", "application/json")
	if o.key != "" {
		req.Header.Set("Authorization", "Bearer "+string(o.key))
	}
	resp, err := o.client.Do(req)
	if err != nil {
		// The transport's error names the address and can carry the request: only the fixed sentence leaves.
		if ctx.Err() != nil {
			return Reply{}, Usage{}, ctx.Err()
		}
		return Reply{}, Usage{}, ErrModelAPI
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return Reply{}, Usage{}, ErrKeyRejected
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return Reply{}, Usage{}, fmt.Errorf("%w (status %d)", ErrModelAPI, resp.StatusCode)
	}
	var out chatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReplyBytes)).Decode(&out); err != nil || len(out.Choices) == 0 {
		if ctx.Err() != nil {
			return Reply{}, Usage{}, ctx.Err()
		}
		return Reply{}, Usage{}, ErrModelAPI
	}
	choice := out.Choices[0]
	var msg chatReplyMessage
	if err := json.Unmarshal(choice.Message, &msg); err != nil {
		return Reply{}, Usage{}, ErrModelAPI
	}
	reply := Reply{Raw: choice.Message}
	if msg.Content != nil {
		reply.Text = *msg.Content
	}
	for _, c := range msg.ToolCalls {
		reply.Calls = append(reply.Calls, ToolCall{ID: c.ID, Name: c.Function.Name, Args: json.RawMessage(c.Function.Arguments)})
	}
	switch choice.FinishReason {
	case "tool_calls":
		reply.Stop = StopToolUse
	case "length":
		reply.Stop = StopMaxTokens
	case "content_filter":
		reply.Stop = StopRefusal
	default:
		reply.Stop = StopEnd
	}
	// Every request has input tokens: a usage without them (or with a negative count) counts nothing.
	if out.Usage == nil || out.Usage.PromptTokens <= 0 || out.Usage.CompletionTokens < 0 {
		return reply, Usage{Unknown: true}, nil
	}
	// prompt_tokens counts cached tokens too, and completion_tokens counts reasoning tokens.
	return reply, Usage{InputTokens: out.Usage.PromptTokens, OutputTokens: out.Usage.CompletionTokens}, nil
}
