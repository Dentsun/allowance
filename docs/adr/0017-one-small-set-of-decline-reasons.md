---
status: accepted
---

# One small set of decline reasons, and what each result tells the agent to do

Picked by Claude on Denton's delegation, 2026-12-05.

Whatever a seller, the chain or a rule says, the agent is given one of eleven reasons and a retry flag, plus a sentence the gateway wrote. This ADR fixes where the mapping tables live, which result an agent can get from `pay_x402`, and what "retryable" means for each. The code is `internal/reasons` (the eleven reasons and the HTTP and transport tables) and `internal/purchases` (the flow, `Result`, `MessageFor`).

## Decision

- **The eleven reasons stay.** No twelfth reason is added. `pending` (a payment that is not settled yet) and `free` (the seller asked for nothing) are statuses of a result, not reasons.
- **Where each table lives.**
  - HTTP and transport go in `internal/reasons`, which imports only the standard library so `budget` can import it. `FromHTTPStatus`: 408 and 504 are `processor_unavailable`, any other status of 400 or more is `seller_error`, anything below 400 is `unknown`. `FromTransport`: a timeout or `context.DeadlineExceeded` is `processor_unavailable`, any other transport failure (a refused connection, a reset) is `seller_error`.
  - Chain and budget errors are mapped in `internal/purchases`, next to the code that sees them: a failed token read (the domain), `budget.ErrBalanceUnavailable` and an unreadable `authorizationState` are `processor_unavailable`; no usable payment option, a malformed `PAYMENT-REQUIRED` header, an amount that is not a whole number and `wallet.ErrUnsupportedRequirements` are `seller_error`; a rule decline carries the reason `budget` chose; an internal fault after a purchase was reserved is `unknown`. A caller that cancelled is never a reason: the context error is returned.
  - Card response codes and issuer errors wait for the card rail (epic A4), which adds its own tables and tests.
- **How the tables are used.** `FromTransport` picks the reason when the first call to a seller fails, before anything is stored. For a payment that was sent, the agent-facing reason follows the outcome, not the HTTP status: `paid_no_delivery` always says `seller_error`, `expired` always says `payment_expired`. Both tables still fill `settlement.reply_reason` in the purchase's stored detail, so the owner can see that a seller timed out and not only that it failed.
- **The results.** `approved` (with the transaction hash and the seller's reply), `declined` (a reason, the retry flag, a sentence), `paid_no_delivery` (the money moved, never retryable), `expired` (a signed payment that was never used), `pending` (not settled yet) and `free` (the seller did not answer 402; its reply comes back as data and nothing is recorded). `Pay` returns an error only for invalid input and internal faults.
- **The retry rule.**
  - A failure before a purchase row is written (the seller is down, offers no usable option, the chain is unreadable) is retryable with the **same** request ID, because nothing was stored.
  - A stored terminal result is replayed for ever, so `retryable` on it means "send it again with a **new** request ID". That is safe: an `expired` purchase's nonce is unused and its window is over, and a declined purchase paid nothing.
  - `pending` is retryable with the **same** request ID: it asks again.
  - `paid_no_delivery` is never retryable, whatever its reason's flag says: paying again would pay twice.
- **Messages are gateway sentences.** `MessageFor` builds them from the rule, the reason and the numbers the gateway checked (the cap, the day's limit and use, the available balance), so an agent can act on them. A seller's text, an RPC error or a database error is never put in one. The sentence for a stored retryable failure ends with the advice to use a new request ID; for a failure with no row, to use the same one.
- **One builder for every answer.** A first call, a replay and a call that waited for another call all build their `Result` from the stored purchase row with one function, so a replay is equal to the first answer (the concurrent test compares twenty results with `reflect.DeepEqual`).

## Considered Options

- **Keep eleven reasons (chosen)** against **adding `pending` as a twelfth.** A pending payment is not a failure; a status says it better and keeps the set the agents' prompts were written against.
- **Map by the seller's error text.** Rejected: it is untrusted input, so a seller could pick the reason an agent sees. Status codes and transport errors are the gateway's own observations.
- **Let `paid_no_delivery` follow the HTTP status** (a 504 would say `processor_unavailable`). Rejected: that reason is retryable, and the money has moved. The raw reason is kept in the stored detail instead.
- **One mapping table for everything in `reasons`.** Rejected for chain and budget errors: `reasons` must not import `budget` or `wallet`, and those errors only make sense where they are raised.
- **Replay a retryable stored failure by running the flow again with the same request ID.** Rejected: the same ID would then pay twice if a seller later changed its mind. A new ID is a new purchase with a new nonce.

## Consequences

- The agent tool in the next task wraps `Result` and maps `ErrInvalidInput` to a tool error; it adds no reason.
- The card rail adds its tables to `reasons` and its own mapping in its own flow, and reuses `Result` and `MessageFor`.
- A body or URL an agent changes under the same request ID is not noticed in this release (ADR 0018): the stored result wins.
- The owner reads the reason, the rule, its numbers and the raw detail from the purchase routes; the agent reads only the sentence.
