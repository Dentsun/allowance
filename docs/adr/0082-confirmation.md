---
status: accepted
---

# Confirmation: a rule can ask the owner, and the purchase waits for the answer

Decided by Denton (the model) and by Claude under Denton's "pick for me" (the details), confirmed 2026-12-11. Amends ADR 0017 with three decline reasons.

## Context

Until now a purchase either passed the rules or was declined. Owners want two modes: the agent pays on its own within its limits, or a person agrees to each purchase. "Approved" already names a purchase that succeeded, so the human step needs its own word.

## Considered Options

- **One model: rules answer allow, ask or deny (chosen).**
- **A separate approval mode per payment method.** Rejected: two mechanisms for one idea.
- **A rule language for when to ask.** Rejected: nobody asked for it; one setting covers the two modes and the middle.
- **The pay tool blocks until the owner answers.** Rejected: a tool call held open for minutes fails on client timeouts.

## Decision

- The human step is called a **confirmation**.
- Each agent has a `confirm` setting: `never`, `always`, or `above` an amount. The per-purchase cap, the daily limit and every other rule apply in all three.
- New agents default to `never` on test money and `always` on real money (ADR 0087). An agent whose wallet is owner-held is always `always` (ADR 0084).
- A purchase that needs a confirmation is reserved as usual and gets the status `awaiting_confirmation`. The pay tool returns that status at once. The agent calls again with the same request ID to read the result; the retry never pays twice (ADR 0018, ADR 0067).
- The owner answers with one of two REST calls, confirm or reject. The built-in pages show waiting purchases with both buttons.
- The wait is 15 minutes by default. After it the purchase is declined and its reservation released.
- After a confirm, the gateway reads the seller's offer again. If the amount or the payee changed, it declines.
- New decline reasons: `confirmation_rejected`, `confirmation_expired` and `seller_terms_changed`.

## Consequences

- The reservation holds the money for the whole wait, so a waiting purchase counts against the daily limit.
- The reconciler expires waiting purchases whose time has run out.
- Telling a person that a confirmation is waiting is the host app's job; the gateway emits the event (ADR 0083).
