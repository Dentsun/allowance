---
status: accepted
---

# Two balances: one shared read, and every chain or issuer read bounded at 5 seconds

Picked by Claude, approved by Denton with the sprint-3 plan, 2026-12-06. Builds on [ADR 0017](0017-one-small-set-of-decline-reasons.md), [ADR 0019](0019-mcp-server.md) and [ADR 0035](0035-onboarding-sends-a-fixed-body-and-the-gateway-freezes-first.md).

## Context

`get_budget` showed the wallet only, with a `card` that always read `{"connected": false}`, and the owner's agent page (a later task) needs the same two balances. Two reads also had no time bound: the first read of the token's signing domain in `pay_x402`, and the issuer's balance call. A paused or hung node held the caller until the caller's own timeout, which is why scenario B9 began with a warm-up payment that cached the domain before the outage.

## Decision

- **One read, `budget.Reader`,** returns the wallet (balance, reserved, available) and the card (connected, link status, available, held). `get_budget` and the owner's pages share it; `mcp.Deps` holds it. It reads the card through a narrow `budget.CardReader`, which `links.Service.CardBalance` implements by reading the agent's link and calling the issuer's `Balance`.
- **The card section** shows `connected` (an active link), `status` (the link's status, `broken` for a connection whose key pair was rejected, or `unavailable`), `available`, `held`, `currency` (`USD`) and `pays`. An agent with no card is `{"connected": false}`. A closing or closed link, or a broken connection, shows its status and no amounts and the issuer is not asked, so `get_budget` and `pay_checkout` agree on whether the card can pay.
- **Every chain read and the issuer read is bounded at 5 seconds.** The reader's wallet and card reads share one bound (`Reader.Timeout`) and run together. A wallet that cannot be read is still the fixed tool error, and `pay_x402`'s first domain read now answers `processor_unavailable` at the bound. A card that cannot be read gives `card.status: "unavailable"` with no amounts, and the wallet part answers. The reconciler's chain reads already had the same 5 seconds.
- **B9 drops its warm-up payment,** since the cold first read is now bounded. B15 and B16 join the `make smoke` list.

## Considered Options

- **A shared reader in `internal/budget` (chosen).** It already owns the balance read and the 5-second timeout, and the pages can use the same object.
- **Reading the issuer inside `internal/mcp`.** Rejected: the owner's page would need a second copy, and `mcp` would import the link and connection tables.
- **Bounding inside `wallet.Chain`.** Not chosen: the callers differ (a pay call, a page, the reconciler) and each already holds the context it should bound.

## Consequences

- A hung issuer costs a `get_budget` call 5 seconds, not the caller's whole timeout, and shows as `unavailable`, never as a zero balance.
- The card's `held` amount exists only where the issuer reports it: the fake issuer holds nothing, so scenarios assert it only against Drizzle.
- `connected: true` with `status: "unavailable"` means the link is active and the issuer did not answer.
