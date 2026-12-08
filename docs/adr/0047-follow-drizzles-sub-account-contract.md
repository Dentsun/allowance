---
status: accepted
---

# The Drizzle adapter follows Drizzle's sub-account contract

Decided by Denton, 2026-12-06. Follows drizzle ADR 0077. Supersedes the issuer-side names in [ADR 0034](0034-issuer-connections.md) (the `agents` scope the check requires), [ADR 0035](0035-onboarding-sends-a-fixed-body-and-the-gateway-freezes-first.md) (the external reference) and [ADR 0037](0037-drizzle-adapter-and-a-drizzle-shaped-fake.md) (Drizzle's one `agents` scope and the scope-less proxy), not their reasoning.

## Context

Drizzle and Pour called its sub-wallets "agents": its routes, events, OAuth scope, dashboard and CLI all used the word. In substance each one is a sub-account with a card and limits: Drizzle holds the money, makes the sub-wallet and enforces its rules, and knows nothing of this gateway's wallets, keys or seller rules. The word came from this gateway's needs, so Drizzle appeared to own agents when it does not. Drizzle renames its public contract (drizzle ADR 0077). The agent stays this gateway's concept; only the names the adapter sends and reads change.

## Decision

- **The adapter in `internal/issuer/drizzle`** moves to `/v1/accounts/{id}/sub-accounts` and `/v1/sub-accounts/{id}`, sends `reference` for what was `external_ref` (still this gateway's agent ID, still the idempotency key for create), and links with the scope `sub-accounts`.
- **A connection saved with the old scope** fails the check and shows `broken`, with a message to relink.
- **`internal/issuer`'s interface does not change;** it is already generic.
- **`internal/issuer/fake`'s handler and `cmd/fakeissuer` serve the new shape,** because they mirror Drizzle's.
- **The owner-facing routes (`/v1/agents/{id}/issuer...`) keep their shape:** the agent is this gateway's.

## Considered Options

- **Follow the new contract with no shim (chosen).** The contract changes on both sides together.
- **Keep a compatibility shim for the old routes (rejected).** Drizzle keeps none, and the project is unreleased.

## Consequences

- This change and Drizzle's rename land together; neither works against the other's old tip.
- Owners with a pair made under the old scope must link a new pair.
- In this repo's words, an agent is connected to an issuer sub-account.
