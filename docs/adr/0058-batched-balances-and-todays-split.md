---
status: accepted
---

# Batched balances and today's split

Picked by Claude, approved by Denton, 2026-12-07. Builds on [ADR 0015](0015-rules-live-in-the-gateway.md), [ADR 0046](0046-refunds-read-from-the-shop-hourly.md) and [ADR 0048](0048-two-balances-one-read-five-second-bound.md).

## Context

The agents page shows each agent's balances and today's spend. Asking for one balance per agent from the page makes the page wait for the slowest issuer, and one hung issuer can blank the whole list. The daily spend already exists as one counter, `limit_usage.used_micro`, per agent and UTC day. The page needs it split by rail, and the split must never disagree with that counter.

## Decision

- **Batched balances on the list.** `GET /v1/agents?include=balances` answers each owner agent's balances through the shared `budget.Reader`. At most 8 reads run at once, under one overall bound of 5 seconds. An agent that misses the bound gets the single read's `unavailable` state, and the other agents still answer. A hung issuer costs that agent its card balance, and its wallet part still answers.
- **No chain or issuer call without `include`.** The default list stays as it is.
- **Owner-only,** as every read (P6). Another owner's agents never appear in the batch.
- **`today` on the balances read and on each batched row:** `{card_micro, wallet_micro, declined}`. Card and wallet are the agent's reservations for the UTC day that are not `released`, grouped by rail. `declined` counts purchases declined by the gateway's own rules today. Declines made by the issuer are not counted.
- **The split is derived, not stored.** The sum of card and wallet must equal `limit_usage.used_micro` for the same day. A test pins that equality, including after a refund releases its share. The read stores no counter of its own.

## Considered Options

- **Derive the split from reservations and check it against the counter (chosen)** against **a second stored counter per rail (rejected).** Two writes per purchase give two places to disagree.
- **One balances request per agent from the page (rejected).** The page would wait on every issuer in turn, and a slow one would hold the rest.
- **A new route for batched balances (rejected).** The list route is the one the page already calls, so no new route is needed.

## Consequences

- A visitor with many agents sees the page within the bound, and each agent that did not answer says so. The bound is per request, not per agent.
- `declined` is a count of the gateway's own refusals only. An issuer decline appears nowhere in today's figures.
- Each batched list call does one query over the day's reservations per agent. That is cheap next to the issuer reads it replaces, and it is the price of having no second counter.
