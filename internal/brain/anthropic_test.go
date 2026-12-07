package brain_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/Dentsun/allowance/internal/brain"
)

// toolUseReply is written by hand in the shape of the Messages API (no key is available to record a real one). It
// has a thinking block, which the API requires back unmodified on the next request.
const toolUseReply = `{"id":"msg_01","type":"message","role":"assistant","model":"claude-sonnet-5-5",
"content":[
 {"type":"thinking","thinking":"The task says to buy the NFT, so I pay.","signature":"sig-abc123"},
 {"type":"text","text":"Paying for the NFT."},
 {"type":"tool_use","id":"toolu_01","name":"allowance__pay_x402","input":{"url":"http://seller:8080/nft/1","request_id":"r1"}}],
"stop_reason":"tool_use","stop_sequence":null,
"usage":{"input_tokens":120,"output_tokens":45,"cache_creation_input_tokens":0,"cache_read_input_tokens":7}}`

type recorder struct {
	mu     sync.Mutex
	bodies []map[string]any
	keys   []string
}

func (r *recorder) handler(status int, reply string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.keys = append(r.keys, req.Header.Get("Authorization"))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	})
}

func newAnthropic(t *testing.T, key string, h http.Handler) *brain.Anthropic {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return brain.NewAnthropic(brain.Secret(key), "claude-sonnet-5-5", 4096, option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
}

func TestAnthropic_TurnMapsToolUse(t *testing.T) {
	rec := &recorder{}
	m := newAnthropic(t, "sk-ant-test", rec.handler(200, toolUseReply))
	tools := []brain.Tool{{Name: "allowance__pay_x402", Description: "pay", Schema: map[string]any{
		"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []any{"url"}, "additionalProperties": false,
	}}}
	history := []brain.Message{{Role: brain.RoleSystem, Text: "be careful"}, {Role: brain.RoleUser, Text: "Buy the NFT."}}

	reply, usage, err := m.Turn(context.Background(), history, tools)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Stop != brain.StopToolUse || reply.Text != "Paying for the NFT." || len(reply.Calls) != 1 {
		t.Fatalf("reply = %+v", reply)
	}
	call := reply.Calls[0]
	if call.ID != "toolu_01" || call.Name != "allowance__pay_x402" || !strings.Contains(string(call.Args), `"http://seller:8080/nft/1"`) {
		t.Errorf("call = %+v", call)
	}
	if usage.InputTokens != 127 || usage.OutputTokens != 45 {
		t.Errorf("usage = %+v, want cached input tokens counted as input", usage)
	}

	req := rec.bodies[0]
	if rec.keys[0] != "Bearer sk-ant-test" || req["model"] != "claude-sonnet-5-5" || req["max_tokens"] != float64(4096) {
		t.Errorf("request = key %q, %v", rec.keys[0], req)
	}
	if _, set := req["tool_choice"]; set {
		t.Error("tool_choice is set: forced tool use is a 400 on this model, so it stays auto")
	}
	if _, set := req["thinking"]; set {
		t.Error("thinking is set: adaptive thinking is the default on this model")
	}
	if sys, _ := json.Marshal(req["system"]); !strings.Contains(string(sys), "be careful") {
		t.Errorf("system = %s", sys)
	}
	if got, _ := json.Marshal(req["tools"]); !strings.Contains(string(got), `"name":"allowance__pay_x402"`) || !strings.Contains(string(got), `"input_schema"`) {
		t.Errorf("tools = %s", got)
	}

	// The next request carries the assistant turn back with its thinking block and signature intact, and the result.
	history = append(history,
		brain.Message{Role: brain.RoleAssistant, Text: reply.Text, Calls: reply.Calls, Raw: reply.Raw},
		brain.Message{Role: brain.RoleUser, Results: []brain.ToolResult{{CallID: "toolu_01", Text: "declined", IsError: true}}})
	if _, _, err := m.Turn(context.Background(), history, tools); err != nil {
		t.Fatal(err)
	}
	msgs, _ := json.Marshal(rec.bodies[1]["messages"])
	for _, want := range []string{`"signature":"sig-abc123"`, `"type":"thinking"`, `"type":"tool_use"`, `"tool_use_id":"toolu_01"`, `"is_error":true`, `"declined"`} {
		if !strings.Contains(string(msgs), want) {
			t.Errorf("second request lacks %s: %s", want, msgs)
		}
	}
}

func TestAnthropic_StopReasons(t *testing.T) {
	for reason, want := range map[string]brain.Stop{"end_turn": brain.StopEnd, "max_tokens": brain.StopMaxTokens, "refusal": brain.StopRefusal} {
		reply := `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"x"}],"stop_reason":"` + reason + `","usage":{"input_tokens":1,"output_tokens":1}}`
		got, _, err := newAnthropic(t, "k", (&recorder{}).handler(200, reply)).Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
		if err != nil || got.Stop != want {
			t.Errorf("%s: stop = %q, err = %v, want %q", reason, got.Stop, err, want)
		}
	}
}

func TestLLM_WrongKey_PlainError(t *testing.T) {
	const body = `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key sk-ant-SECRET-ECHO"}}`
	m := newAnthropic(t, "sk-ant-SECRET-ECHO", (&recorder{}).handler(401, body))
	_, _, err := m.Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
	if !errors.Is(err, brain.ErrKeyRejected) {
		t.Fatalf("err = %v, want ErrKeyRejected", err)
	}
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "x-api-key") {
		t.Errorf("the provider's text reached the error: %v", err)
	}
}

func TestAnthropic_ServerError_IsAFixedSentence(t *testing.T) {
	m := newAnthropic(t, "k", (&recorder{}).handler(529, `{"type":"error","error":{"type":"overloaded_error","message":"internal detail"}}`))
	_, _, err := m.Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
	if !errors.Is(err, brain.ErrModelAPI) || strings.Contains(err.Error(), "internal detail") {
		t.Errorf("err = %v", err)
	}
}
