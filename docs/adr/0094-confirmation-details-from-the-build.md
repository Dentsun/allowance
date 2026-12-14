---
status: accepted
---

# Confirmation details from the build: the reconciler rejects a closed agent's waits, and a resumed card purchase checks the session before the profile

Decided by Claude in the reviews of stream 2, tasks 3 and 4 (confirmation on both rails), 2026-12-13. Amends ADR 0090.

## Context

Building and reviewing confirmation on both rails showed four places where ADR 0090 needed more than it said.

- **A purchase that parks after its agent closed.** Closing an agent rejects its waiting purchases, but a purchase reserved before the close and parked after it would wait on a closed agent until its deadline, holding its reservation. Locking the agent at park closes the gap but makes park queue behind a purchase that holds the agent across a chain balance read, and a park that times out was declined as `unknown`, which cannot be retried.
- **A park that fails.** Declining it as `unknown` ends a purchase the agent could have retried.
- **The card profile on resume.** The resumed card flow sent the owner's profile before reading the session again, so a shop that changed its session during the wait (up to 10 minutes) still received the owner's name and address.
- **The reason after a re-read.** Any failure of the re-read was reported as `seller_terms_changed`, including a seller that could not be reached.

## Decision

- Park does not lock the agent. The reconciler's pass that expires waits also rejects a waiting purchase whose agent is closed (`confirmation_rejected`, reservation released, one event). Such a purchase waits until the next pass that reaches it, and a confirm for it is refused because the agent is not active. A closed agent takes precedence over an expired wait: the reason is `confirmation_rejected`.
- A park that fails on a database error leaves the purchase `reserved`. The agent gets the pending result, and the reconciler expires the purchase as `payment_expired`, which can be retried.
- On a card resume the gateway reads the session before sending the profile and compares it with the session sealed at park. Any change to the total, merchant, handler or provider declines as `seller_terms_changed`, and no profile is sent. The strict read after the profile stays, since a goods session is payable only once it has an address.
- On a resume, only a reply that arrives and no longer describes the same payable offer is `seller_terms_changed`. A seller that cannot be reached declines with its transport reason, and a 408, 429 or 5xx with the HTTP status table's reason (`seller_error`, or `processor_unavailable` for 408 and 504). On the card rail every other non-200 reply also keeps its own reason; on the wallet rail any other 4xx means the offer is gone, so it is `seller_terms_changed`.

## Consequences

- A purchase parked after its agent closed holds its reservation until a reconciler pass reaches it, usually the next one (30 seconds).
- On a card resume the shop is read twice before the token is asked for.
