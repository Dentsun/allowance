---
status: accepted
---

# Refunds: the reconciler reads the shop's order hourly and releases the reservation once

Picked by Claude, approved by Denton with the sprint-3 plan, 2026-12-06. Builds on [ADR 0015](0015-rules-live-in-the-gateway.md) and [ADR 0036](0036-card-checkout-one-open-purchase-per-session.md).

## Context

When a shop refunds a card purchase, the money comes back through the issuer's clearing, but the gateway still counts the purchase against the agent's daily limit and shows it `approved`. The gateway has to learn of the refund and undo its own count exactly once, however often it looks.

## Decision

- **Once an hour, on the injected clock,** the reconciler reads Shop3's `GET /v1/orders/{id}` for card purchases approved in the last 7 days.
- **`refunded` moves the purchase `approved` to `refunded` by a conditional update.** In the same transaction its reservation goes `committed` to `released`, and that reservation's `usage_date` counter drops by the amount. A second read finds no `approved` row and changes nothing.
- **The gateway moves no money.** It returns through the issuer's clearing.
- `refunded` shows in `list_purchases` and the purchase API.

## Considered Options

- **Poll the shop's order (chosen).** Shop3 already serves the order; the gateway needs no inbound endpoint.
- **A webhook from the shop (rejected for now):** an inbound route, its authentication, and a retry story on both sides.
- **Learn refunds from the issuer (rejected for now):** the issuer sees a credit, not which purchase it undoes.

## Consequences

- A refund shows up to an hour late, and only within 7 days of approval.
- The counter release happens once by construction, so a repeated check is safe.
