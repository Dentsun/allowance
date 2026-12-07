---
status: accepted
---

# Trace context on every outbound client, export off by default, and B14 built before Drizzle's settlement

Picked by Claude, approved by Denton with the sprint-3 plan, 2026-12-06. Builds on [ADR 0007](0007-combined-scenarios-check-twice.md) and [ADR 0012](0012-go-libraries-and-tools.md).

## Context

B18 follows one purchase from `pay_checkout` to the issuer's hold in one trace, so every call the gateway makes to another system has to carry `traceparent`. The gateway has no tracing today. B14 needs Drizzle's settlement milestone, which is being built in the same sprint.

## Decision

- **Every outbound client gets an `otelhttp` transport:** the seller, the payment provider, the issuer, the shop checkout and the chain RPC. Each call carries `traceparent`, and each MCP tool call is a server span.
- **Spans export over OTLP/HTTP only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.** Off by default.
- **Modules:** `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` v0.69.0 (already an indirect dependency) and `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp` on the v1.46.0 line, ADR 0012's pin; newer lines need Go 1.26.
- **B14's scenario file and gateway check are built against the fake issuer now;** its smoke check is fixed in A5.5 once Drizzle's settlement lands.

## Considered Options

- **The `otlptracehttp` line:** v1.46.0, ADR 0012's pin, chosen over newer lines, which need Go 1.26.
- **Build B14 now against fakes (chosen)** against **waiting for Drizzle's settlement:** the sprint builds parts that need Drizzle's settlement against fakes and fixes them once it lands.

## Consequences

- Two direct dependencies, pinned to lines that build on Go 1.25.4.
- B14's full check waits for Drizzle's settlement; until A5.5 passes it, only the gateway check runs.
- The smoke wiring that starts a collector is ADR 0044's, not this ADR's.

## Amendment when built (A5.2, 2026-12-06)

- **`otelhttp` is v0.70.0, not v0.69.0.** `otlptracehttp` v1.46.0 requires it, and it builds on Go 1.25.4 (Shop3 and Drizzle run it); `go.opentelemetry.io/otel/sdk` v1.46.0 joins as the third direct module, because the tracer provider is the SDK's. Resolving this also raised `golang.org/x/oauth2` from v0.35.0 to v0.36.0 and added `golang.org/x/net`, `google.golang.org/grpc` and `google.golang.org/protobuf` as indirect modules.
- **The chain RPC's span carries no URL.** `otelhttp` records the full URL on a client span, and a chain RPC provider's key is often in its path or query (P4), so the RPC client uses a small transport that starts a span named `chain rpc` with no URL and injects `traceparent`. The other clients use `otelhttp`, whose spans hold the URL.
- **Without an exporter the provider still makes span contexts,** so `traceparent` is sent and a caller's trace continues; only the export is off.
