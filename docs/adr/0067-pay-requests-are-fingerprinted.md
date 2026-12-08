---
status: accepted
---

# Pay requests are fingerprinted: a reused request ID with a different request is refused

Picked by Claude on Denton's delegation, confirmed by Denton with the sprint-6 plan, 2026-12-07. Amends the first bullet under "Known limits" of [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md); builds on [ADR 0017](0017-one-small-set-of-decline-reasons.md) and [ADR 0024](0024-idempotency-keys.md).

## Context

The REST middleware already stores a fingerprint with each idempotency key and answers 409 when the same key arrives with a different request (ADR 0024). The pay path has no equivalent. `purchases.Pay` answers from the stored purchase for any body under a known request ID, so an agent that reuses an ID for another URL, method or body is told the result of the earlier payment. The money is safe (one ID still pays at most once), but the agent believes a purchase it never made succeeded or failed.

## Considered Options

- **Refuse with a tool error (chosen).** The caller made a mistake, so it is told so; nothing is sent to the seller and nothing is written.
- **A new decline reason.** Rejected: a decline reason (ADR 0017) is a payment outcome with a retry instruction, and a reused ID is not an outcome of any payment. That set stays as it is.
- **Return the stored result (today).** Rejected: it answers a different request with another request's payment.

## Decision

- `Pay` computes an HMAC-SHA256 over the method, the URL and the body as the agent sent them, keyed as the REST middleware keys its fingerprint (derived from the gateway's signing secret). It is computed before validation fills in any delivery address, so a gateway rewrite never changes it. The task ID is not part of it.
- The hash is stored on the purchase row when the row is created.
- A lookup that finds a purchase under the request ID compares the hash, and so does the branch that finds a row inserted by a concurrent call. A mismatch returns `ErrRequestIDReused` before any seller call and before any write. The MCP layer maps it to a tool error that tells the agent to use a new request ID for a new purchase.
- A row with no hash (created before the column existed) replays as before.
- `pay_checkout` takes no fingerprint: its key is the checkout session, so another session is already another key.

## Consequences

- An agent that changes its mind under the same ID gets an error it can act on, and the same request still gets the stored result.
- The "known limits" bullet in ADR 0018 about a changed body or URL no longer holds; ADR 0018's text is left as written and this ADR is the record of the change.
- The hash does not hide anything: it is a keyed digest of input the agent already holds, and it appears in no result, log or error.
- "Before any seller call" holds when the calls come one after another. In a race, a losing call that passed the first lookup before the winner's row committed may already have sent the unpaid first request before `Reserve` finds the mismatch; it still signs nothing, pays nothing, reserves nothing and writes no row.
