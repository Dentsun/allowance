---
status: accepted
---

# A payment starts only for an active agent: the statement that moves a purchase to paying checks the agent

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Amends ADR 0090.

## Context

The owner's confirm call checks that the agent is active, replies, and the payment runs in the background (ADR 0090). The background payment loads the agent but never looks at its status. An owner who freezes or closes the agent between the confirm and the payment still has it pay on the wallet rail. Closing an agent rejects only purchases that are still waiting, and a confirmed purchase is no longer waiting.

The same gap exists without a confirmation: a purchase reserved a moment before a freeze goes on to pay.

Freezing is the owner's stop button. It should stop everything that has not been sent yet.

## Considered Options

- **The statement that moves a purchase to `paying` requires an active, unexpired agent (chosen).** One place, in the database, for every purchase on both rails.
- **The background payment reads the agent before it pays.** Rejected as the guarantee: a freeze can land between the read and the payment. It stays as an early check.
- **Leave it.** Rejected: a freeze that does not stop a payment is not a stop.

## Decision

- The one statement that moves a purchase from `reserved` to `paying` also requires that the purchase's agent has the status `active` and is not past its expiry. It already refuses an unconfirmed purchase (P7); this is the same pattern.
- A purchase refused there is declined with the reason a new purchase from that agent would get, and its reservation is released, with one event. A closed agent has no reason of its own (a new purchase from it is refused before any rule runs), so its purchase is declined as `agent_frozen`, not retryable. (Added when built.)
- The resumed payment and the first-time payment also check the agent before anything leaves the gateway (a signature, the owner's profile, a card token request). That check saves work and keeps the profile from a shop when the agent is frozen. The statement is what guarantees the property.
- New safety property **P8: a frozen, closed or expired agent never starts a payment.** Its tests freeze and close an agent between a confirm and the payment, and between a reservation and the payment, on both rails, and check that the seller's paid call count stays zero.

## Consequences

- A purchase reserved just before a freeze is declined instead of paid. The agent can ask again after the owner unfreezes it.
- A payment that already reached `paying` is not stopped by a later freeze: it has been sent, and the reconciler settles it as before.
- ADR 0090's line "other rule changes made during the wait are not checked again" still holds for limits and seller lists. The agent's status is checked again.
