package telemetry_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Dentsun/allowance/internal/telemetry"
)

// restoreGlobals puts the tracer provider and propagator back when the test ends.
func restoreGlobals(t *testing.T) {
	t.Helper()
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTracerProvider(tp); otel.SetTextMapPropagator(prop) })
}

// headerServer answers 200 and keeps the traceparent of every request.
type headerServer struct {
	*httptest.Server
	mu      sync.Mutex
	headers []string
}

func newHeaderServer(t *testing.T) *headerServer {
	t.Helper()
	s := &headerServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.headers = append(s.headers, r.Header.Get("traceparent"))
		s.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *headerServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.headers...)
}

func get(t *testing.T, ctx context.Context, rt http.RoundTripper, url string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

// With no OTEL_EXPORTER_OTLP_ENDPOINT the provider still makes span contexts, so traceparent reaches the other systems,
// and a collector at the default address is never needed.
func TestTrace_ExporterOffByDefault(t *testing.T) {
	restoreGlobals(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	shutdown, err := telemetry.Setup(context.Background(), "allowance-gateway")
	if err != nil {
		t.Fatal(err)
	}
	ctx, root := otel.Tracer("test").Start(context.Background(), "root")
	srv := newHeaderServer(t)
	get(t, ctx, telemetry.Transport(http.DefaultTransport), srv.URL)
	root.End()

	h := srv.seen()
	if len(h) != 1 || !strings.HasPrefix(h[0], "00-"+root.SpanContext().TraceID().String()+"-") {
		t.Fatalf("traceparent = %q, want one in the root's trace %s", h, root.SpanContext().TraceID())
	}
	done, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := shutdown(done); err != nil {
		t.Fatalf("shutdown with no exporter: %v", err)
	}
}

// With the endpoint set, ended spans are posted to it as OTLP/HTTP.
func TestTrace_ExporterOnWhenEndpointIsSet(t *testing.T) {
	restoreGlobals(t)
	posts := make(chan string, 8)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	shutdown, err := telemetry.Setup(context.Background(), "allowance-gateway")
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("test").Start(context.Background(), "one")
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-posts:
		if p != "/v1/traces" {
			t.Fatalf("collector got a post to %s, want /v1/traces", p)
		}
	default:
		t.Fatal("the collector received nothing")
	}
}

// A chain RPC provider's key is often in the URL, so its client span must not carry the URL (P4), and the call still
// carries traceparent.
func TestTrace_ChainRPCSpanCarriesNoURL(t *testing.T) {
	restoreGlobals(t)
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	srv := newHeaderServer(t)
	ctx, root := tp.Tracer("test").Start(context.Background(), "root")
	get(t, ctx, telemetry.RPCTransport(http.DefaultTransport), srv.URL+"/v2/not-a-real-provider-key?apikey=not-a-real-query-key")
	root.End()

	if h := srv.seen(); len(h) != 1 || !strings.HasPrefix(h[0], "00-"+root.SpanContext().TraceID().String()+"-") {
		t.Fatalf("traceparent = %q, want one in the root's trace", h)
	}
	ended := rec.Ended()
	if len(ended) != 2 {
		t.Fatalf("%d spans ended, want the root and the rpc span", len(ended))
	}
	for _, s := range ended {
		if s.Name() != "root" && s.Name() != "chain rpc" {
			t.Errorf("unexpected span %q", s.Name())
		}
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.String(), "not-a-real") {
				t.Errorf("span %s carries %s=%s", s.Name(), a.Key, a.Value.String())
			}
		}
	}
}
