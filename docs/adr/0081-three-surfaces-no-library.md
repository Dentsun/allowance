---
status: accepted
---

# One service with three surfaces: MCP, a REST API and events out

Decided by Denton, 2026-12-11.

## Context

Allowance should be easy to build into another app and still work alone. Today it has MCP for agents, a REST API and plain pages for owners (ADR 0020), and no way to tell another app that something happened.

## Considered Options

- **One self-hosted service with three surfaces (chosen).**
- **An importable Go library as well.** Rejected: everything is under `internal/` today, and a public package surface would have to stay stable for callers in one language only.
- **Hand-written client SDKs.** Rejected: the OpenAPI document already lets a host app generate a client.

## Decision

- Agents use MCP. A host app uses the REST API. The gateway sends events out (ADR 0083).
- The built-in pages stay, so the tool works with no host app.
- No importable library and no hand-written SDK in the first version of the open tool.

## Consequences

- A host app in any language integrates over HTTP.
- The REST API and the event names are the public contract and change with care.
