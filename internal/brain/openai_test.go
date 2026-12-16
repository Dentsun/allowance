package brain_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Dentsun/allowance/internal/brain"
)

// toolCallsReply is written by hand in the shape of the Chat Completions reference (no key is available to record a
// real one). It carries a field the adapter does not know, which must still go back verbatim.
const toolCallsReply = `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-test",
"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"Paying for the NFT.",
 "refusal":null,"provider_note":"keep-me",
 "tool_calls":[{"id":"call_01","type":"function","function":{"name":"allowance__pay_x402","arguments":"{\"url\":\"http://seller:8080/nft/1\"}"}}]}}],
"usage":{"prompt_tokens":120,"completion_tokens":45,"total_tokens":165,"prompt_tokens_details":{"cached_tokens":7}}}`

func chatReply(finish, content, usage string) string {
	return `{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"` + finish +
		`","message":{"role":"assistant","content":` + content + `}}]` + usage + `}`
}

func newOpenAI(t *testing.T, key string, h http.Handler) *brain.OpenAI {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return brain.NewOpenAI(brain.Secret(key), srv.URL+"/v1/", "gpt-test", 4096)
}

func TestOpenAI_TurnMapsToolCalls(t *testing.T) {
	rec := &recorder{}
	var mu sync.Mutex
	var paths []string
	m := newOpenAI(t, "sk-test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		rec.handler(200, toolCallsReply).ServeHTTP(w, r)
	}))
	tools := []brain.Tool{{Name: "allowance__pay_x402", Description: "pay", Schema: map[string]any{
		"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []any{"url"},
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
	if call.ID != "call_01" || call.Name != "allowance__pay_x402" || string(call.Args) != `{"url":"http://seller:8080/nft/1"}` {
		t.Errorf("call = %+v, args %s", call, call.Args)
	}
	if usage.InputTokens != 120 || usage.OutputTokens != 45 || usage.Unknown {
		t.Errorf("usage = %+v, want prompt_tokens (cached ones included) and completion_tokens", usage)
	}

	req := rec.bodies[0]
	mu.Lock()
	path := paths[0]
	mu.Unlock()
	if path != "POST /v1/chat/completions" || rec.keys[0] != "Bearer sk-test" || req["model"] != "gpt-test" || req["max_completion_tokens"] != float64(4096) {
		t.Errorf("request = %s, key %q, %v", path, rec.keys[0], req)
	}
	if _, set := req["tool_choice"]; set {
		t.Error("tool_choice is set: it stays auto")
	}
	msgs, _ := json.Marshal(req["messages"])
	if !strings.Contains(string(msgs), `{"content":"be careful","role":"system"}`) || !strings.Contains(string(msgs), `{"content":"Buy the NFT.","role":"user"}`) {
		t.Errorf("messages = %s", msgs)
	}
	if got, _ := json.Marshal(req["tools"]); !strings.Contains(string(got), `"type":"function"`) || !strings.Contains(string(got), `"name":"allowance__pay_x402"`) || !strings.Contains(string(got), `"parameters":{`) {
		t.Errorf("tools = %s", got)
	}

	// The next request carries the assistant message back as the provider sent it, then one tool message per result.
	history = append(history,
		brain.Message{Role: brain.RoleAssistant, Text: reply.Text, Calls: reply.Calls, Raw: reply.Raw},
		brain.Message{Role: brain.RoleUser, Results: []brain.ToolResult{{CallID: "call_01", Text: "declined", IsError: true}, {CallID: "call_02", Text: "fine"}}})
	if _, _, err := m.Turn(context.Background(), history, tools); err != nil {
		t.Fatal(err)
	}
	second, _ := json.Marshal(rec.bodies[1]["messages"])
	for _, want := range []string{`"provider_note":"keep-me"`, `"id":"call_01"`, `"arguments":"{\"url\":\"http://seller:8080/nft/1\"}"`,
		`{"content":"Error: declined","role":"tool","tool_call_id":"call_01"}`, `{"content":"fine","role":"tool","tool_call_id":"call_02"}`} {
		if !strings.Contains(string(second), want) {
			t.Errorf("second request lacks %s: %s", want, second)
		}
	}

	// An assistant message without the provider's copy cannot be sent back faithfully.
	bad := append(history[:2:2], brain.Message{Role: brain.RoleAssistant, Text: "x"})
	if _, _, err := m.Turn(context.Background(), bad, nil); err == nil {
		t.Error("an assistant message without Raw was accepted")
	}
}

func TestOpenAI_StopReasons(t *testing.T) {
	for reason, want := range map[string]brain.Stop{
		"stop": brain.StopEnd, "tool_calls": brain.StopToolUse, "length": brain.StopMaxTokens, "content_filter": brain.StopRefusal, "something_new": brain.StopEnd,
	} {
		reply := chatReply(reason, `"x"`, `,"usage":{"prompt_tokens":1,"completion_tokens":1}`)
		got, _, err := newOpenAI(t, "k", (&recorder{}).handler(200, reply)).Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
		if err != nil || got.Stop != want {
			t.Errorf("%s: stop = %q, err = %v, want %q", reason, got.Stop, err, want)
		}
	}
}

func TestOpenAI_UsageMapsToCost(t *testing.T) {
	reply := chatReply("stop", `null`, `,"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`)
	_, usage, err := newOpenAI(t, "k", (&recorder{}).handler(200, reply)).Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := testPrice.Cost(usage); got != 3000 {
		t.Errorf("cost of %+v = %d micros, want 3000 (1000 in at $2 and 100 out at $10 per million)", usage, got)
	}
	// Every request has input tokens, so a usage with none (or a negative count) is no count at all.
	for name, u := range map[string]string{
		"no usage": "", "a null usage": `,"usage":null`, "an empty usage": `,"usage":{}`,
		"other field names": `,"usage":{"input_tokens":10,"output_tokens":5}`, "a negative count": `,"usage":{"prompt_tokens":10,"completion_tokens":-5}`,
	} {
		_, usage, err = newOpenAI(t, "k", (&recorder{}).handler(200, chatReply("stop", `"x"`, u))).Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
		if err != nil || !usage.Unknown {
			t.Errorf("%s: usage = %+v, err = %v, want Unknown", name, usage, err)
		}
	}
}

// chatServer answers each request with the next reply, the last one repeated.
func chatServer(t *testing.T, replies ...string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		r := replies[min(n, len(replies)-1)]
		n++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(r))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func toolCall(id, name, args string) string {
	return fmt.Sprintf(`{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]`, id, name, args)
}

// A provider that reports no token counts leaves the cost cap unkeepable: a priced run reports the turn's worst case
// and stops before any tool runs; an unpriced (local) run goes on.
func TestOpenAI_NoUsageEndsTheRunWhenPriced(t *testing.T) {
	pay := toolCall("call_1", "allowance__pay_x402", `{"url":"http://seller/nft/1"}`) + "}"
	finish := toolCall("call_2", "allowance__finish_task", `{"summary":"done"}`) + "}"

	g := newGatewayRig(t)
	srv := chatServer(t, pay, finish)
	err := brain.Run(ctx(t), g.config(brain.NewOpenAI("", srv.URL, "gpt-test", 1000), &bytes.Buffer{}))
	if !errors.Is(err, brain.ErrNoUsage) {
		t.Fatalf("err = %v, want ErrNoUsage", err)
	}
	if len(g.paid) != 0 || len(g.reports) != 1 || g.reports[0].CostMicro == 0 {
		t.Errorf("paid = %v, reports = %+v: want no payment and one report of the worst case", g.paid, g.reports)
	}

	g = newGatewayRig(t)
	cfg := g.config(brain.NewOpenAI("", chatServer(t, pay, finish).URL, "gpt-test", 1000), &bytes.Buffer{})
	cfg.Price = brain.Price{}
	if err := brain.Run(ctx(t), cfg); err != nil {
		t.Fatalf("an unpriced run: %v", err)
	}
	if len(g.paid) != 1 || g.summary != "done" {
		t.Errorf("an unpriced run: paid = %v, summary = %q", g.paid, g.summary)
	}
}

func TestOpenAI_WrongKey_PlainError(t *testing.T) {
	const body = `{"error":{"message":"Incorrect API key provided: sk-SECRET-ECHO","type":"invalid_request_error","code":"invalid_api_key"}}`
	for _, status := range []int{401, 403} {
		m := newOpenAI(t, "sk-SECRET-ECHO", (&recorder{}).handler(status, body))
		_, _, err := m.Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
		if !errors.Is(err, brain.ErrKeyRejected) {
			t.Fatalf("%d: err = %v, want ErrKeyRejected", status, err)
		}
		if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "Incorrect") {
			t.Errorf("%d: the provider's text reached the error: %v", status, err)
		}
	}
}

func TestOpenAI_ServerError_IsAFixedSentence(t *testing.T) {
	cases := map[string]http.Handler{
		"a 500":            (&recorder{}).handler(500, `{"error":{"message":"internal detail"}}`),
		"a 429":            (&recorder{}).handler(429, `{"error":{"message":"internal detail"}}`),
		"not JSON":         (&recorder{}).handler(200, `internal detail`),
		"no choices":       (&recorder{}).handler(200, `{"id":"c","choices":[],"error":"internal detail"}`),
		"a redirect":       http.RedirectHandler("http://internal-detail.example/", http.StatusFound),
		"a closed address": nil,
	}
	for name, h := range cases {
		var m *brain.OpenAI
		if h == nil {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			m = brain.NewOpenAI("k", srv.URL, "gpt-test", 10)
		} else {
			m = newOpenAI(t, "k", h)
		}
		_, _, err := m.Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
		if !errors.Is(err, brain.ErrModelAPI) || strings.Contains(err.Error(), "internal") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: err = %v, want a fixed sentence", name, err)
		}
	}
}

func TestOpenAI_KeyNeverLogged(t *testing.T) {
	const secret = "sk-proj-THE-SECRET-VALUE" //nolint:gosec // test value
	m := newOpenAI(t, secret, (&recorder{}).handler(401, `{"error":{"message":"bad key `+secret+`"}}`))
	_, _, err := m.Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil)
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("model", "model", m, "err", err)
	for _, s := range []string{fmt.Sprintf("%v %+v %#v", m, m, m), err.Error(), buf.String()} {
		if strings.Contains(s, secret) {
			t.Errorf("the key leaks: %s", s)
		}
	}
}

func TestOpenAI_NoKey_NoAuthorizationHeader(t *testing.T) {
	rec := &recorder{}
	m := newOpenAI(t, "", rec.handler(200, chatReply("stop", `"x"`, "")))
	if _, _, err := m.Turn(context.Background(), []brain.Message{{Role: brain.RoleUser, Text: "hi"}}, nil); err != nil {
		t.Fatal(err)
	}
	if rec.keys[0] != "" {
		t.Errorf("Authorization = %q, want none for an empty key", rec.keys[0])
	}
}

// The loop against a fake Chat Completions server: the real adapter, the real MCP client, the gateway rig.
func TestRun_OpenAIAdapter_ClaimsPaysAndFinishes(t *testing.T) {
	usage := `,"usage":{"prompt_tokens":1000,"completion_tokens":100}}`
	srv := chatServer(t,
		toolCall("call_1", "allowance__pay_x402", `{"url":"http://seller/nft/1"}`)+usage,
		toolCall("call_2", "allowance__finish_task", `{"summary":"bought one"}`)+usage)
	g := newGatewayRig(t)
	var out bytes.Buffer
	if err := brain.Run(ctx(t), g.config(brain.NewOpenAI("sk-test", srv.URL, "gpt-test", 1000), &out)); err != nil {
		t.Fatalf("Run: %v\n%s", err, &out)
	}
	if len(g.paid) != 1 || g.paid[0] != "http://seller/nft/1" || g.summary != "bought one" {
		t.Errorf("paid = %v, summary = %q", g.paid, g.summary)
	}
	if len(g.reports) != 2 || g.reports[0].CostMicro != 3000 || g.reports[1].CostMicro != 3000 {
		t.Errorf("reports = %+v", g.reports)
	}
}
