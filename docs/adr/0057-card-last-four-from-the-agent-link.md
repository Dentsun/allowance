---
status: accepted
---

# Card last four from the agent's own link

Picked by Claude, approved by Denton, 2026-12-07. Builds on [ADR 0034](0034-issuer-connections.md) and [ADR 0047](0047-follow-drizzles-sub-account-contract.md).

## Context

An owner wants to see which card an agent pays with, shown as the last four digits. The gateway already stores those four digits on the agent's issuer link, written when the link is made and when the card is replaced. The issuer's own dashboard also shows card digits, but that serves the issuer's dashboard and is not something the gateway needs in order to show them.

## Decision

- **The balances read carries the digits.** `card` in `GET /v1/agents/{id}/balances`, and in each row of the batched agents list (ADR 0058), gains `last4` and the link's `status`. Both come from the agent's issuer link row.
- **The card number is never read.** The query selects the stored last four and nothing else. No read path returns a card number, and a test checks that a balances response holds no run of 13 to 19 digits.
- **No link, no `card`.** An agent with no link has no `card` object, as today.
- **The agent page and the list show the digits** as "•••• 4242", in the monospaced face. A purchase's "Paid from" shows the agent's current last four.
- **No change to the issuer.** Allowance needs nothing from Drizzle for this.

## Considered Options

- **Digits from the link row (chosen)** against **waiting for the issuer to add digits to its sub-account list (rejected).** The gateway already holds the digits, so the wait buys nothing.
- **A last-four column on each purchase (deferred).** It would show the card that paid each purchase, not the agent's current card. That needs a column and a migration, so it is a backlog item.

## Consequences

- The digits are the ones stored when the link was made or the card was replaced. The gateway does not refresh them from the issuer on each read.
- A purchase's "Paid from" changes when the owner replaces the card, because it shows the current digits, not the digits in force at the time of the purchase.
