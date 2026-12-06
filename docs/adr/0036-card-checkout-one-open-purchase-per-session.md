---
status: accepted
---

# Card checkout: one open purchase per session, tied to it by the purchase key

Picked by Claude on Denton's delegation, 2026-12-06. Builds on [ADR 0017](0017-one-small-set-of-decline-reasons.md), [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md), [ADR 0029](0029-retryable-card-decline-does-not-hold-the-session.md), [ADR 0030](0030-checkout-follows-acp-2026-04-17.md), [ADR 0032](0032-seller-descriptor-and-http-only-in-local.md) and [ADR 0035](0035-onboarding-sends-a-fixed-body-and-the-gateway-freezes-first.md), and amends ADR 0029 for one outcome.

## Context

`pay_checkout` pays a shop's checkout session with the card the owner's issuer gave the agent. The tool takes only `shop_url` and `checkout_session_id`. The amount, the merchant, the card and the payment provider come from the shop, the issuer link and the gateway's settings, never from the agent. Six questions had no answer in the earlier ADRs:

- **There is no request ID.** The session plays that part. ADR 0029 says the retry after a retryable decline is a new purchase, and twenty concurrent calls on one session must still make one purchase.
- **An unclear complete may already have charged the card.** Shop3's acquirer can authorize and then answer 503. Shop3 has then recorded a pending payment with the gateway's token, and resolves it on the next complete for the session (any key) or in its own reconciler. Releasing the purchase at that point, and letting the agent retry with a new token, would count the money as unspent while it was spent.
- **Does the caller read the session again before retrying?**
- **When is the token stored, relative to marking the purchase `paying`?** Storing the token needs the token.
- **How does the reconciler settle a card payment?** Several purchases (other agents, earlier attempts) may target one session, and a session read carries no order.
- **Where may a card go?** The shop names its provider; the gateway must not send a card to a URL the shop chose.

## Decision

1. **The dedupe key is the session plus an attempt number the gateway makes.** It is `checkout <host:port> <session_id>#<n>`, separated by spaces. Purchases are unique on (agent, dedupe key) across both rails, and an x402 request ID may hold `:`, `/` and `#` but never a space, so no request ID (from the agent, or from seller text it copied) can name a checkout purchase. The gateway walks `n = 1, 2, ...`:
   - a purchase that is `reserved` or `paying` is awaited;
   - one that is `approved`, or `declined` for a reason that is not retryable, is the answer as stored;
   - one that is `declined` for a retryable reason, or `expired`, sends the walk on to `n + 1`;
   - no purchase means `n` is the new attempt.

   Twenty concurrent first calls all compute `n = 1`, and the unique key keeps one purchase. The same holds for twenty concurrent retries after a code 91. At most one purchase per agent and session is open at any time.
2. **An unclear complete holds the session. This amends ADR 0029** for `acquirer_unavailable` on complete.
   - The first complete call settles only on a 200 it can parse (by its content), a 400, 404 or 409 (released as `seller_error`: Shop3 answers these before it records any payment), or a 422 (released as `unknown` and logged, since it means a bug).
   - Anything else gets exactly one retry with the same key and the same token: any 5xx, a timeout, any transport error, a connection reset included, or an unparseable 200. A transport error never goes through the seller-error mapping, which would release money that may have moved.
   - After that retry, and in every reconciler replay, only these settle: a parseable 200 by its content; a 409 that carries an `order`, approved with that order and committed; a 409 with no order, or a 404, `expired` and released.
   - Anything else leaves the purchase `paying`. The agent gets `pending`, retryable, and is told to call again for the same session. The reconciler finishes it.
   - A 503, a timeout or a transport error from the **token** request releases the purchase as `processor_unavailable`, retryable. The provider's contract says no card message was sent.
3. **The caller's retry reads nothing first.** The same-key retry already answers both questions: a stored 200 means the first attempt went through, and anything else is a fresh try.
4. **The token comes first, then the intent**, as x402 signs and then stores. The order is: reserve, open the card, request the token keyed by the purchase ID, then one statement that seals the token into `signed_payment` (keystore purpose `signed payments`, AAD `purchases:<id>`) and moves the purchase to `paying` with the non-secret record under `raw.checkout`, then complete. A crash between the token and the mark leaves a `reserved` purchase and a token that only the dead process knew. Nobody can spend it, the reconciler expires the purchase after two minutes, and nothing is charged.
5. **The reconciler settles by replaying complete, never by a session read.** A `paying` checkout purchase is due a minute after its token's `expires_at`. The reconciler opens the sealed token and replays complete with the purchase-ID key and the same body. It settles by the "after the retry" rules above, except that a `token_rejected` 200 is `expired` and released, because the token died unused. Once the token has expired the acquirer refuses a fresh authorization with it, so a replay can only find an authorization that already happened: the reconciler still never sends a new payment. A replay that stays unclear leaves the purchase `paying` and moves it to the back of the reconciler's queue, and a purchase not yet due is never listed, so neither holds up the other purchases.
6. **`ALLOWANCE_PAYMENT_PROVIDERS` maps a provider name to a base URL** (P5). It is a comma list of `name=url`. The name is the `psp` a session names (Shop3 says `mock` or `network-sim`) and matches `^[a-z0-9-]{1,32}$`. The URL passes the same check as the issuer URL: https, or http only when `ALLOWANCE_ENV` is `local`, with a host and no credentials, query or fragment. A trailing slash is trimmed, a duplicate name is an error, and unset means no providers. A provider the session names that is not on the list is `seller_error`, before any purchase exists and before any card is read.

Also:

- **The card path reads the session's provider, merchant and handler at `capabilities.payment.handlers[0]`** (`psp`, `config.merchant_id`, `id`), and the total at the `totals` entry of type `total`, in cents. The gateway reserves `cents * 10,000` micros in `USD`, which `budget.Reserve` now accepts for the card source (and only `USDC` for the wallet). The token's maximum comes back through `issuer.ExactCents`; a remainder releases the purchase as `unknown`.
- **The token is bound to this merchant, this session, at most the total, `USD`, and 4 minutes 30 seconds.** If the shop's total rises after the read, its complete exceeds the token's maximum, the shop answers `token_rejected`, and the purchase is a `payment_mismatch`, released.
- **A merchant ID that differs from the shop's descriptor is `payment_mismatch`**, recorded and released before any token is requested.
- **The card response codes map to reasons in `internal/reasons`.** Code 14 within 10 seconds of onboarding is `processor_unavailable` (the card is still opening); later it is `no_funding_source`. The reconciler always treats a code 14 as late. A decline with no code, or a code that is not two digits, is `unknown` and released: Shop3 replays its stored 200, so leaving it `paying` would hold the session for good.
- **No funding source is answered before anything is recorded** for an agent with no link, a link through a connection that is not active, or a gateway with no card opener. A link that is `closing` or `closed` is a recorded decline from check-and-reserve (ADR 0035). A link out of step is `processor_unavailable`, unrecorded.

## Considered Options

- **A derived attempt key (chosen)** against **a `request_id` input.** Twenty calls with twenty IDs would make twenty purchases, reservations and tokens on one session, and it changes the tool's input.
- **A separator other than a space (rejected).** With `:`, `/` or `#`, an x402 request ID could equal a checkout key, and the walk would answer the checkout with that x402 row.
- **Release on any 503 from complete, as ADR 0029 first said (rejected).** Shop3 may already have authorized with the gateway's token and will resolve that payment later, so the release would let the agent pay twice.
- **Mark `paying` before the token request (rejected).** The token would have to be stored by a second write, leaving a `paying` purchase with nothing to replay.
- **Settle in the reconciler by reading the session (rejected).** The read carries no order and cannot tell this purchase's payment from another's.

## Consequences

- A non-retryable decline (frozen, over a cap, code 51) blocks that session for that agent for good. The agent needs a new session, which is what "the session plays the role of the request ID" means.
- After an unclear outcome, a 409 that carries an order is approved for this purchase. If another buyer paid the session in the same window, the agent is over-counted, never under-counted. That fails safe for P1.
- A second call for the same session while a purchase is `paying` waits and answers `pending`; it never starts attempt 2 until the reconciler has settled the first.
- net/http may resend a request that carries an `Idempotency-Key` when a reused connection drops before any reply. That resend has the same key and body, so it is the same request to the shop and to the provider.
- The card path first runs against the real Shop3 when the Drizzle adapter arrives (task A4.5). Until then it runs against an in-repo double shaped after Shop3's own sources, and the Compose gateway offers no issuer, so only the no-issuer scenario (B20) runs end to end. B11, B12 and B13 are integration tests.
- `MessageFor` still says "USDC" for the cap and daily-limit declines of a card purchase.
- After the retry, a 409 whose body is not JSON (a proxy error page, say) stays unclear, because an order it might carry cannot be read. The purchase stays `paying` and every pass replays it until a readable answer settles it. Shop3 always sends JSON on 409.

## Revisit if

Shop3 or the provider changes which answers it stores or when it records a payment, the ACP version moves, the attempt walk grows long enough to matter (cap it), a session read starts to carry the order, or a `paying` checkout stays unclear for many passes (cap the replays).
