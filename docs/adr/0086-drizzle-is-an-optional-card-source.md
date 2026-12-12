---
status: accepted
---

# Drizzle is one optional card source in the main codebase, not a branch

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11. Adds to ADR 0034 and ADR 0037.

## Context

The general tool must not depend on Drizzle and Pour. The issuer interface (ADR 0028) and the route scoped by issuer name (ADR 0034) already exist, but the gateway's start-up, the connection form and some pages name Drizzle directly. Denton suggested moving the Drizzle version to its own branch.

## Considered Options

- **One codebase, Drizzle as an optional adapter (chosen).**
- **A separate long-lived branch for the Drizzle version.** Rejected: every change to the main line has to be merged across, and the three-system demo breaks whenever that is skipped.

## Decision

- Drizzle stays in the main codebase as one implementation of the issuer interface, off unless the operator configures it.
- The parts that name Drizzle outside its adapter are removed: the start-up wiring, the connection form's fixed fields and the pages.
- With no issuer configured, the gateway runs with wallets only and shows no card features.
- The three-system setup becomes an example in the repository.

## Consequences

- The default run does not mention Drizzle.
- No other repository calls the issuer-connection route, so this needs no change in Drizzle and Pour or Shop3.
- A second card source is one more adapter that passes the shared issuer tests.
