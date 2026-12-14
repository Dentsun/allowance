---
status: accepted
---

# x402 is the headline flow, card checkout is the second, and no browser flow is built yet

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11.

## Context

There are three ways an agent could pay. Over x402 the agent never sees an amount, a payee or a key. In the card checkout the card goes only to a payment provider on the operator's list. On an ordinary website the card would be typed into a page the agent controls, which breaks two published safety properties.

Checked on 2026-12-11: x402 defines stablecoin schemes only. No card or fiat scheme exists, and no service was found that takes a card and pays an x402 seller. Card money over a 402 flow is a different protocol, MPP, which pays with a Stripe one-time token. Stripe Link for agents pays through MPP, is limited to the United States and is behind a waitlist.

## Considered Options

- **x402 first, card checkout kept, no browser flow (chosen).**
- **x402 only.** Rejected: it drops a working flow and the three-system demo for no gain in safety.
- **All three flows now.** Rejected: the browser flow needs a browser runtime and a real card issuer, and it weakens the safety properties.
- **MPP and Stripe Link now.** Rejected: access is gated, so the work could not be run or verified.

## Decision

- The first version of the open tool pays x402 sellers as its main flow and keeps the card checkout (ADR 0030) as the second flow.
- No browser flow is built. If one is added, it sits behind an explicit "unsafe" switch and pays only with a card made to be exposed (single use, or capped to one purchase).
- MPP with Stripe Link is the next flow to add, as a pair. Documents write "Stripe Link" in full, because "link" already names the tie between an agent and its issuer card.
- No new card source is added until a flow exists that a new card could pay through. Stripe Issuing is the first candidate.

## Consequences

- The safety properties in `AGENTS.md` stay as written.
- "Seller" keeps its meaning: a merchant that sells over x402.
- A payer with only a card cannot pay an x402 seller; they need USDC first.
