# Architecture decisions

Read this index first, then open only the ADRs your task depends on. Every ADR here is accepted. Numbers are local to this repo: drizzle-and-pour and shop3 have their own ADRs with the same numbers and different meanings, so cite as "allowance ADR 0010" outside this repo. Numbers reserved in `docs/plan.md` but not yet written are not listed here.

## Repo and project rules

- 0001 Apache-2.0 licence
- 0002 The design spec stays private
- 0003 Git hooks and agent setup stay local
- 0004 Public repository, governance files first
- 0005 Acceptance scenario and safety property IDs are public
- 0006 CI runs only on release pull requests

## Testing and verification

- 0007 The all-three scenarios are checked twice: against fakes in every task, for real before a release
- 0011 A by-hand Base Sepolia smoke test

## Tooling and infrastructure

- 0009 Foundry runs from a pinned image; templ is pinned in `./bin`
- 0010 Local ports that do not collide with the other two repos
- 0031 The combined setup builds the sibling repos from this repo's Compose
- 0033 Shop3 joins the stack through a Compose override, and its end-to-end test has its own build tag

## Runtime behaviour

- 0008 The issuer connection is checked every five minutes
- 0032 The gateway reads a seller's descriptor before the first call, and plain-http sellers work only in a local environment
- 0034 Issuer connections: the issuer URL comes from configuration, and the route is scoped by name

## Card payments and the issuer

- 0028 The issuer interface reads the main balance and agent status, and syncs only four rules
- 0029 A retryable card decline does not hold the checkout session
- 0030 Checkout follows ACP 2026-04-17, as Shop3 built it
- 0035 Onboarding sends a body that cannot change, the real rules follow, and the gateway acts before the issuer
- 0036 Card checkout: one open purchase per session, tied to it by the purchase key (amends 0029 for an unclear complete)
- 0037 The Drizzle adapter, a Drizzle-shaped fake server for the gateway check, and three issuer-suite adjustments
- 0038 make smoke runs Drizzle and Pour as its own Compose project, joined by one network (amends 0031)

## Adding one

Take the next free number, copy the shape of the nearest existing ADR (context, options considered, decision, consequences), and add a line to the matching group above in the same change.
