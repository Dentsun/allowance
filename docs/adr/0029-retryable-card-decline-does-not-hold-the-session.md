---
status: accepted
---

# A retryable card decline does not hold the checkout session

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-05.

## Context

A checkout payment is deduplicated per agent. If the key were the checkout session, a decline that is only temporary would block the session for ever: the stored result is replayed, so the agent could not try again. Three card outcomes are temporary: response code 91 (the issuer could not be reached), code 14 (invalid card number) within 10 seconds of onboarding, when the issuer may not have the new card yet, and `acquirer_unavailable`. Every other decline (51 insufficient funds, 57, 61, 62 and the rest) is final for that purchase, and a stored result is correct.

## Decision

- **A retryable decline holds nothing.** When a purchase ends in one of the three outcomes above, it is stored with `retryable: true`, its reservation is released, and the checkout session is not tied to it.
- **The retry is a new purchase.** The agent sends a new request ID, as ADR 0017 already says for any stored retryable result. It gets a new payment token and a new reservation.
- **Shop3's one-order-per-session rule is the backstop.** The shop creates at most one order for a session. If a first attempt had in fact gone through, the retry finds the order and the gateway does not pay twice.
- **Non-retryable declines are unchanged:** released, not retryable, replayed for the same request ID.

## Considered Options

- **No hold for a retryable decline (chosen).** Smallest change, and it reuses the rule agents already follow for wallet payments.
- **Dedupe by checkout session for all outcomes.** Rejected: a code 91 outage would make the session unusable, and the agent would have to start a new session for the same goods.
- **Reuse the declined purchase and run it again with the same ID.** Rejected for the reason in ADR 0017: one ID must be one payment attempt, and the payment token's key is the purchase ID, so a second try would be a replay of the first.
- **Let the gateway retry on its own.** Rejected: the agent is better placed to decide (a price may have changed), and silent retries hide outages.

## Consequences

- The agent can see several purchases for one session. Only one can end `approved`.
- Code 14 is retryable only for 10 seconds after onboarding, so it needs the time the agent was onboarded.
- The card-code reason table lists which codes are retryable; a new code is final until it is added there.
- A price change between attempts is caught by the token's maximum, not by this rule.

## Revisit if

A retryable decline is ever followed by two orders for one session, Shop3 drops its one-order rule, or the issuer reports a decline code that is temporary but not on this list.
