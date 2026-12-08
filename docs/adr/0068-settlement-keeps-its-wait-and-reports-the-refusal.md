---
status: accepted
---

# Settlement keeps its safety wait, stores the seller's reply first and reports a refusal

Picked by Claude on Denton's delegation, confirmed by Denton with the sprint-6 plan, 2026-12-07. Builds on [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md), whose settlement steps and reconciler it hardens.

## Context

Three gaps remain in how a signed payment is settled:

- The seller's second reply lives only in memory. If the transaction that settles the row fails, the row stays `paying` and the reconciler later settles it with no reply, so the seller's body is lost.
- When the seller refuses and the authorization is still unspent, the row waits until the signed window ends plus ten seconds before it becomes `payment_expired`. The refusal is visible only in the row's raw detail, so the caller sees an expiry with no reason.
- Two settlers on one row (the caller and the reconciler) are covered by compare-and-set, but no test runs them against each other.

## Considered Options

- **Keep the wait, store the reply, say why (chosen).** The state of the row never changes early; only what the caller is told improves.
- **Release at once on a refusal.** Rejected: the seller may still hold the signed authorization and the token accepts it until `validBefore`. A release followed by a later spend would leave money moved with no record.
- **A second settlement path for refusals.** Rejected: two paths that move money must be kept in step, and the existing one already ends with one winner.

## Decision

- After the second call returns, one compare-and-set write (`where status = 'paying'`, bounded by the database timeout and retried twice) stores the seller's reply in the row before settlement starts. Settlement keeps it, and a reconciler that settles a row with no in-memory reply reads the stored one.
- A seller refusal with an unspent authorization still waits to the end of the window plus the slack. Nothing is released before then.
- An expired row keeps its reason and rule. Its message names the seller's refusal when there is one.
- A test runs the caller and the reconciler on one `paying` row and asserts one winner, one commit of the reservation and one move of the counter.

## Consequences

- A database fault while settling no longer loses the seller's body or the reason for a refusal.
- A refused payment still ties up its reservation for about 70 seconds. That is the cost of never releasing money the chain could still spend.
- One more write per paid purchase, on the row the caller already holds.
- The reconciler pages through every due purchase by `(updated_at, id)`, 100 a page, until a short page, so stuck rows no longer hide the rest. ADR 0018's "at most 100 per pass" now holds only for withdrawals and faucet grants.
