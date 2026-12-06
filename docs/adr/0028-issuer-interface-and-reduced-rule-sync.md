---
status: accepted
---

# The issuer interface reads the main balance and agent status, and syncs only four rules

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-05.

## Context

A connected issuer (Drizzle and Pour is the first) holds the card and a sub-account for each agent. The gateway needs two reads the interface did not have: the owner's main balance at the issuer (to refuse an allocation the owner cannot fund) and the agent's status (to know when a closed agent is really closed). It also has to keep the issuer's limits in step with the owner's rules.

The two systems do not describe rules the same way. The gateway filters by a free-text category and an allowed-hosts list where an empty list is a separate flag (`any_seller`); Drizzle filters by a four-digit merchant category code (MCC). The gateway lets a limit be 0 (which declines everything, ADR 0015); Drizzle's smallest limit is 1 cent. A Drizzle list that is empty means any merchant, and an omitted field on `PATCH` means unchanged. Mapping every rule would need a category-to-MCC table and a way to say "matches nothing" that Drizzle does not have.

## Decision

- **`Issuer` gains `Account(ctx, c) (IssuerAccount, error)`.** It returns the issuer's account ID and the owner's main available balance, in micros.
- **`Balance` also returns the agent's status.** The reply is `Balance{AvailableMicros, HeldMicros, Status}`. Closing an agent keeps the link `closing` until the status reads `closed`.
- **`SyncRules` sends four things:** the per-purchase cap, the daily limit, freeze and expiry. The cap is floored to whole cents and is at least 1 cent.
- **Categories, blocked categories and allowed sellers stay in the gateway.** The gateway checks them before any card payment, so the issuer's limits are a second layer on top of them (ADR 0015).
- **No category-to-MCC table and no "matches nothing" marker.**

## Considered Options

- **Sync four rules (chosen).** Every value maps one to one, and nothing in the sync can widen what the gateway allows.
- **Sync every rule, with a category-to-MCC table.** Rejected: a table to build and keep right for a field the gateway already enforces, and a wrong row would block a legitimate purchase at the issuer with no way for the owner to see why.
- **Sync allowed sellers as a merchant list, with a placeholder merchant for "none".** Rejected: Drizzle has no "matches nothing" value, so the marker would be a fake merchant ID that could one day exist.
- **Read the balance through the existing `Balance` call.** Rejected: that call is per agent, and the owner's main balance is not an agent's.

## Consequences

- A cap below 1 cent (under 10,000 micros) reaches the issuer as 1 cent, so the issuer's limit can be looser than the gateway's there. The gateway still declines first, so a payment cannot pass that the gateway would refuse.
- Flooring means the issuer's cap is never above the gateway's.
- Until a changed rule has synced, card payments are refused as `processor_unavailable`. Wallet payments are unaffected.
- A rule set directly in Drizzle (scenario B13) reaches the issuer's layer only, so it can make a payment fail but never pass.
- The issuer never sees categories or sellers, so it cannot refuse a purchase on those. Only the gateway does.

## Revisit if

Drizzle adds category rules that map cleanly, a second issuer needs them, or owners are confused by declines that come from the issuer's layer and not from their own rules.
