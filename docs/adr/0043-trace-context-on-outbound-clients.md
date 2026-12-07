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

- **`otelhttp` on the existing clients (chosen)** against **hand-written header propagation (rejected):** the library already handles the W3C format and the spans, and is already in the module graph.
- **Export off by default (chosen)** against **always on (rejected):** a run without a collector would log failed exports.
- **Build B14 now against fakes (chosen)** against **waiting for Drizzle's settlement (rejected):** it would serialise the two streams.

## Consequences

- Two direct dependencies, pinned to lines that build on Go 1.25.4.
- B14's full check waits for Drizzle's settlement; until A5.5 passes it, only the gateway check runs.
- The smoke wiring that starts a collector is ADR 0044's, not this ADR's.
