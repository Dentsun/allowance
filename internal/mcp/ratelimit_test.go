package mcp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/ratelimit"
)

func TestAgentRate_OverBurst_429_PlainBody_RetryAfter(t *testing.T) {
	srv := serve(t, Deps{Pay: &fakePayer{}, Limit: ratelimit.New(5, 2, clock.NewFake(time.Now()))})
	// post sends one request and returns its status, Retry-After, Content-Type and body.
	post := func() (int, string, string, string) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer k")
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // a test server on loopback
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get("Content-Type"), string(body)
	}
	for i := range 2 {
		if status, _, _, _ := post(); status == http.StatusTooManyRequests {
			t.Fatalf("request %d inside the burst was refused", i)
		}
	}
	status, retry, contentType, body := post()
	if status != http.StatusTooManyRequests || retry != "1" {
		t.Fatalf("over the burst: %d, Retry-After %q; want 429 and 1", status, retry)
	}
	if body != "Too many calls from this agent. Try again later.\n" || !strings.HasPrefix(contentType, "text/plain") {
		t.Errorf("refusal body %q, Content-Type %q", body, contentType)
	}
}
