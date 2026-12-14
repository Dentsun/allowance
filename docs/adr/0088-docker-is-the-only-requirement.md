---
status: accepted
---

# A first run needs only Docker, and PostgreSQL stays

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11.

## Context

A first run needs Go, Docker, make and bash. The aim is a clone to a first test purchase in about ten minutes with one command and no other repository.

## Considered Options

- **One `docker compose up` that builds from the cloned source (chosen).**
- **Published images.** Rejected for now: faster on first run, but it needs a release pipeline and an outward-facing publish for every version.
- **A single binary with an embedded database.** Rejected: the spending-limit guarantee rests on PostgreSQL row locks, and the local test chain needs Docker anyway.

## Decision

- Docker is the only requirement. One `docker compose up` builds the gateway inside Docker and starts it with PostgreSQL, a local test chain and a sample x402 seller.
- The run ends with a funded test agent and the one command that connects an MCP client to it (ADR 0080).
- PostgreSQL stays the only database.
- `make` targets remain for contributors.

## Consequences

- The first run spends a few minutes building.
- The default run starts no card source and no sibling repository.
- Published images can be added later without changing the Compose file's shape.
