---
status: accepted
---

# An issuer link is written as an intent first, and a recovery job finishes it

Picked by Claude on Denton's delegation, confirmed by Denton with the sprint-6 plan, 2026-12-07. Amends the second bullet of the decision in [ADR 0035](0035-onboarding-sends-a-fixed-body-and-the-gateway-freezes-first.md), which wrote the link row inside the request's transaction.

## Context

Connecting an agent creates an agent, a card and an opening allocation at the issuer. ADR 0035 inserts the link row first and then calls the issuer, but all inside the request's transaction. If the gateway dies after the issuer made the agent and before that transaction commits, nothing is stored here: the issuer holds an agent and an allocation of the owner's money that the gateway does not know about. AGENTS asks for intent before effect, and a rolled-back row is not a record.

## Considered Options

- **Commit a pending row, then call, then activate (chosen).** The intent survives a crash, and the issuer call is repeatable because the issuer keys the agent by the gateway's agent ID (ADR 0035).
- **A compensating delete at the issuer.** Rejected: it cannot run after a crash, which is the case that matters.
- **Accept and document.** Rejected: the leftover is owner money held for an agent that cannot be used.

## Decision

- A `status` column on the link (`pending` or `active`, existing rows `active`).
- `Onboard` commits a `pending` row in its own short transaction before the issuer call. The issuer call is as before. The final transaction sets `active` together with the card, the rules and the onboarding time.
- Every reader of links sees only `active` rows. A pending link is not listed, not reported as connected and not payable.
- A recovery job in the gateway runs every minute, finds pending links older than 30 seconds and runs the same `Onboard` path with the same body, which the issuer answers with the same agent. After ten failed attempts the link stays pending and a log line names the agent ID, never a key or a card.
- The job is designed for one gateway process, as the hosted deploy runs (ADR 0059).

## Consequences

- A crash at any point leaves a pending row that the job completes, never an issuer agent without a record here.
- A repeated or concurrent onboarding for one agent still ends with one link and one issuer agent.
- The repeat-safety depends on the issuer treating the agent ID as its key. That is checked against the issuer's contract in the task, and the task stops if it does not hold.

### Implementation note

- "Readers see only `active`" means a pending link is never read as a link. The readers exclude `pending` rather than keep only `active`, because a `closing` link must stay readable: the card gate records its decline, the sync loop offboards it and the card view reports it. Only onboarding and the recovery list read a pending row.
- The intent commits through a separate two-connection pool before the request locks the agent. In the request's own transaction, the insert's key check on the agent row would wait on that request's lock; through the request pool, a burst of connects that each hold a connection would starve it. Opening a connection per intent was the other option, at the cost of a handshake per connect; returning `202` and calling the issuer after the commit was rejected because it changes the connect reply. Since ADR 0092 the agent lock no longer blocks the key check; the pool reason stands.
- The intent stores the opening allocation, the request time and the recovery attempt count, so recovery resends the same body, ages the intent on the gateway's clock and keeps its limit across restarts. A repeat with another opening allocation answers `409 issuer_conflict` without calling the issuer.
- A pending row is never deleted by the gateway, even after a refusal, because an earlier attempt's lost reply may have made the issuer agent. It keeps the connection in use (ADR 0034) until a repeat or the job finishes it. An agent closed while its link is pending is finished and then set `closing`, so the reconcile loop returns its money.
