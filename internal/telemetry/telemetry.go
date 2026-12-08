// Package telemetry sets up the gateway's traces (ADR 0043): a tracer provider and the W3C propagator, an exporter that
// is off unless OTEL_EXPORTER_OTLP_ENDPOINT is set, and the transports that put traceparent on every outbound call.
package telemetry

import (
	"context"
	"net/http"
	"os"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Setup installs the global tracer provider and the W3C TraceContext propagator, and returns the shutdown to call before
// the process exits. Without an exporter the provider still makes span contexts, so traceparent reaches the other
// systems and a trace started by a caller continues; nothing leaves the process. Spans are exported over OTLP/HTTP only
// when OTEL_EXPORTER_OTLP_ENDPOINT (or the traces variant) is set.
func Setup(ctx context.Context, service string) (shutdown func(context.Context) error, err error) {
	res, err := resource.New(ctx, resource.WithTelemetrySDK(), resource.WithFromEnv(), resource.WithAttributes(attribute.String("service.name", service)))
	if err != nil {
		return nil, err
	}
	opts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res)}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
	}
	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, nil
}

// Transport wraps base so each call is a client span and carries traceparent. It reads the global provider when it is
// called, so build clients after Setup. The span records the full URL (otelhttp's rule): use RPCTransport for a URL that
// can hold a key.
func Transport(base http.RoundTripper) http.RoundTripper { return otelhttp.NewTransport(base) }

// RPCTransport wraps base like Transport, but its span carries no URL: a chain RPC provider's key is often in the path
// or the query (P4), and otelhttp would copy the URL into the span.
func RPCTransport(base http.RoundTripper) http.RoundTripper { return rpcTransport{base} }

type rpcTransport struct{ base http.RoundTripper }

func (t rpcTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, span := otel.Tracer("allowance/telemetry").Start(r.Context(), "chain rpc", trace.WithSpanKind(trace.SpanKindClient))
	defer span.End()
	r = r.Clone(ctx)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(r.Header))
	return t.base.RoundTrip(r)
}
