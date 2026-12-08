package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const callerTraceparent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

// withTraceparent sends the caller's trace context on every request, as a runner or an outside client would.
type withTraceparent struct{ bearer }

func (w withTraceparent) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("traceparent", callerTraceparent)
	return w.bearer.RoundTrip(r)
}

// A tool call is one server span, a child of the caller's span (ADR 0043). It carries the tool's name and nothing the
// agent sent or the seller answered (P4).
func TestTrace_ToolCall_ServerSpanContinuesTheCallersTrace(t *testing.T) {
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTracerProvider(tp); otel.SetTextMapPropagator(prop) })
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})

	srv := serve(t, Deps{Pay: &fakePayer{}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transport := &sdk.StreamableClientTransport{Endpoint: srv.URL, HTTPClient: &http.Client{Transport: withTraceparent{bearer{"k"}}}}
	session, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	if _, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "pay_x402", Arguments: payArgs()}); err != nil {
		t.Fatal(err)
	}

	var spans []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == "pay_x402" {
			spans = append(spans, s)
		}
	}
	if len(spans) != 1 {
		t.Fatalf("%d spans named pay_x402, want 1", len(spans))
	}
	s := spans[0]
	parent := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{"traceparent": callerTraceparent}))
	if s.SpanKind() != trace.SpanKindServer || s.SpanContext().TraceID() != parent.TraceID() || s.Parent().SpanID() != parent.SpanID() {
		t.Errorf("span kind %v trace %s parent %s, want a server span under the caller's span %s", s.SpanKind(), s.SpanContext().TraceID(), s.Parent().SpanID(), parent.SpanID())
	}
	for _, a := range s.Attributes() {
		if v := a.Value.String(); strings.Contains(v, "seller.example") || v == "r1" {
			t.Errorf("span attribute %s=%s carries what the agent sent", a.Key, v)
		}
	}
}
