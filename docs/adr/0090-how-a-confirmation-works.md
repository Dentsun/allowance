---
status: accepted
---

# How a confirmation works: the owner's confirm pays in the background, and the database refuses an unconfirmed payment

Decided by Claude while planning stream 2 of the open tool, approved by Denton 2026-12-13. Adds to ADR 0082.

## Context

ADR 0082 says a rule can ask the owner, and the purchase waits. It leaves open how the wait fits the pay flow, what the owner's confirm call does, and what holds the safety property P7: a purchase that needs a confirmation is never signed or paid without one.

Three facts shape the answer:

- A task stops at 300 seconds or 30 steps by default, and the wait is up to 15 minutes. Once a task reaches its limit the gate refuses the agent's calls, so a repeat call may never come. It cannot be what pays.
- A payment can take over a minute (the seller's settlement, the chain). The owner client gives up after 30 seconds, and a second try carries a fresh idempotency key.
- The reconciler expires a `reserved` purchase two minutes after its last change.

## Considered Options

- **The owner's confirm call carries the payment, which runs in the background (chosen).**
- **The agent's repeat call pays after a confirm.** Rejected: the task may have ended, and an agent that never calls again leaves a confirmed purchase unpaid.
- **The confirm call pays before it replies.** Rejected: it outlasts the owner client's timeout, and the second try arrives under a new key.

## Decision

The scope is wallets the gateway holds and the card rail. How an owner-held wallet (ADR 0084) signs at the confirm is decided with that wallet.

**The flag and the guard**
- Reserve sets `needs_confirmation` when it inserts the purchase, from the confirm setting it read under the agent lock. A purchase never gains or loses the flag later.
- The one statement that moves a purchase to `paying` refuses when `needs_confirmation` is true and `confirmed_at` is empty. That statement runs before the x402 paid request and before the card `complete` call, so the database guarantees that no unconfirmed purchase is paid.
- Signing (x402), sending the owner's profile to the shop and asking the payment provider for a card token all come earlier than that statement. They are held back by where the flow parks, and the P7 tests check that none of them happens before a confirm.

**Where the flow parks**
- x402: after the amount and payee checks, before the payment is signed. The nonce comes from the purchase ID and the validity window is taken at signing, so nothing goes stale while the owner decides.
- Card rail: after the amount and merchant checks, before the profile is sent. On resume the funding-link, issuer-sync and profile checks run again before the profile is sent. A failure ends the purchase and releases its reservation: no link is `no_funding_source`, an issuer not yet synced is `processor_unavailable` (retryable), an incomplete profile is `profile_incomplete`.

**The status changes**, each one compare-and-set:
- Park: `reserved` to `awaiting_confirmation`, storing `confirm_by` (now plus the wait) and the resume state.
- Confirm: `awaiting_confirmation` to `reserved`, setting `confirmed_at` and `updated_at`, only while `confirm_by` is in the future. Refreshing `updated_at` keeps the reconciler from expiring the purchase mid-payment.
- Reject: `awaiting_confirmation` to `declined` with `confirmation_rejected`, releasing the reservation.
- Expiry: the reconciler moves `awaiting_confirmation` past `confirm_by` to `declined` with `confirmation_expired`, releasing the reservation.
- A confirm or reject on a purchase that is not waiting, or past its deadline, is refused with `409 purchase_not_waiting`. Losers of a race get the same.

**The confirm call**
- `POST /v1/purchases/{id}/confirm` replies `202` with the purchase at once. The payment is started after the commit, on the gateway's background-job context, and tracked with the other jobs, so a shutdown cancels it and waits for it. Once shutdown has begun, a confirm starts no new payment.
- Confirm locks the agent and refuses with `409 agent_not_active` when the agent is frozen, closed or past its expiry. The purchase keeps waiting. Other rule changes made during the wait are not checked again: the confirm is the owner's own decision on this purchase.
- Closing an agent rejects its waiting purchases (`confirmation_rejected`) in the same transaction as the close, with their events, so a closed agent holds no reservation for a purchase that can never be paid.
- After a confirm the gateway reads the seller's offer again. A changed amount or payee, or a reply that is no longer an offer to pay, declines as `seller_terms_changed`, and that reply is not kept. A seller that cannot be reached declines with the reason the first call would have given (`seller_error` or `processor_unavailable`).
- `POST /v1/purchases/{id}/reject` replies `200` with the declined purchase.

**Settings and storage**
- The wait is `ALLOWANCE_CONFIRM_SECONDS`: 900 by default, from 60 to 86400. On the card rail it is at most 10 minutes: the shop's checkout session lives 15, and the cap narrows, but cannot remove, the case of a confirm arriving after the session closed.
- The deadline is stored on the purchase when it parks, so changing the setting does not move waits already running.
- The confirm setting is written by its own statement and does not raise the rules version. A raise makes card payments wait for the issuer to catch up, for a setting the issuer never sees. The API's description of the rules version says so.
- What the payment needs to resume (the URL, method, body and payee, or the checkout session) is sealed in its own column with its own associated data (`purchase-resume:<id>`), not in the purchase's public detail. Otherwise the agent's request body would be readable through the purchase read.

## Consequences

- A known limit: if the gateway stops between a confirm and the payment, the purchase is not resumed. A `reserved` purchase expires two minutes later and its reservation is released; a `paying` one is settled by the reconciler. The agent can ask again with a new request ID (on the card rail, the next call on the same session opens a new attempt), and the owner confirms again; the old request ID replays the expired result.
- Twenty confirms at once, or a confirm racing a reject or the expiry, end with one winner and one payment.
- The owner can confirm or reject through the REST API, the pages and `allowancectl`.
