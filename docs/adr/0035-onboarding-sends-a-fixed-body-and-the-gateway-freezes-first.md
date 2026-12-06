---
status: accepted
---

# Onboarding sends a body that cannot change, the real rules follow, and the gateway always acts before the issuer

Picked by Claude on Denton's delegation ("pickforme"), 2026-12-06. Builds on [ADR 0015](0015-rules-live-in-the-gateway.md), [ADR 0024](0024-idempotency-keys.md), [ADR 0028](0028-issuer-interface-and-reduced-rule-sync.md) and [ADR 0034](0034-issuer-connections.md).

## Context

Connecting an agent to its owner's issuer creates an agent, a card and an opening allocation there. Four problems had no answer in the earlier ADRs:

- **A lost reply cannot be retried with a changed body.** The issuer keys onboarding on the gateway's agent ID, and answers the same ID with a different body as a conflict. The gateway writes inside the request's transaction, and a reply that is not 2xx rolls that transaction back, so after a failed attempt nothing of it is stored: no link row, no copy of what was sent. If the owner changes a rule before the retry, a body built from the current rules differs from the first one. The interface cannot look an agent up by its external reference, and the issuer's own ID for it was never learned.
- **A freeze does not raise `rules.version`**, and neither does the expiry. A retry loop that compares `rules_synced_version` with the version alone would never resend a freeze that failed.
- **"The gateway first, then the issuer" cannot be seen from inside the request.** The gateway's change is not committed, and the agent row is locked, until the handler returns.
- **ADR 0034 says onboarding must lock the connection row `for share` so a removal cannot slip in.** A single `update ... where not exists (links)` that is already waiting on that lock does not look again at links committed meanwhile: it carries on with the answer it computed before it waited.

## Decision

- **Onboarding sends only what cannot change between attempts:** the agent ID, its name, its expiry, the opening allocation of this request, and the smallest limits the issuer accepts (1 cent for the per-purchase cap and for the daily limit). It then sends the real rules with `SyncRules`, in the same request. A lost reply is repaired by repeating the request: the issuer returns the same agent without a card number, and the gateway asks `ReplaceCard`. Nothing is created twice, and a rule changed in between cannot cause a conflict. Only the opening allocation can differ between two attempts, and that is the owner's own request: the issuer's conflict answer is `409 issuer_conflict`, and repeating the first amount repairs it. If `SyncRules` fails after onboarding, the link is saved unsynced and the loop sends the rules. The agent's card is then limited to 1 cent until they land, which fails safe.
- **The link row is inserted first, then the issuer is called, all in the request's transaction,** holding the agent row lock and the connection row `for share`. A second request for the same agent waits on the link row and then gets `409 already_connected`. An agent is connected once: a closed link stays closed, because the issuer would answer a second onboarding of the same ID with the closed agent.
- **The gateway acts first, and the issuer is told after the commit.** The idempotency middleware gets a small `afterCommit` hook: a handler registers work that runs once the transaction is committed, before the reply is sent, and never when the request fails. Freeze, unfreeze, a rule change, closing an agent and disconnecting register `Reconcile` for the agent. A failure is logged and leaves the link out of step; the loop (every 30 seconds) retries. A replayed reply does not run the hook again.
- **"In step" is two facts, not one:** `rules_synced_version` equals the agent's `rules.version`, and a new column `issuer_frozen` equals whether the agent is frozen here. `Reconcile` sends the rules when the version moved, then the freeze state when it differs, and records each step when it succeeds. It holds the link row `for update skip locked` during the issuer calls, so two passes (the hook and the loop, or two gateways) never send an older state after a newer one.
- **Expiry is sent once, at onboarding.** An agent's expiry cannot be changed here, so there is nothing to keep in step, and the gateway declines an expired agent itself. The issuer can move an expiry but not remove one; since the gateway's never changes, the mapping is: no expiry here, none sent.
- **Card payments wait for the issuer.** `budget.Reserve` for a card payment returns `ErrCardUnsynced` while the link is not in step. It is no decline, so nothing is stored or counted and the same request ID works once the sync lands; the pay flow, which comes with the card checkout task, must answer it as `processor_unavailable` and test that end to end. A link that is closing or closed is a recorded decline, `no_funding_source`. An agent with no link at all is not judged there: the card flow needs the link for the card number and answers that case itself. Wallet payments are unaffected.
- **Disconnecting and closing go through `closing`.** `DELETE /v1/agents/{id}/issuer`, and closing an agent that has a link, mark the link `closing` in the request and commit it. `Reconcile` then reads `Balance`: if the issuer reports the agent `closed` the link becomes `closed`, if it reports `closing` nothing happens, otherwise it calls `Offboard`. The money returns to the owner's main balance at the issuer.
- **Connection changes take the connection row `for update` first.** Removing a connection, or linking a pair for another account, runs a `select ... for update` statement on the row before its count of connected agents. That statement waits for an onboarding that holds the row `for share`, and the next statement sees the link it committed. A test holds the lock by hand to prove this: without the lock statement the removal succeeded with a link in place.
- **The card number is sealed under its own keystore purpose, `issuer cards`, bound to the agent ID.** Replies carry the last four digits and the expiry; the number is in no reply, stored reply, log line or activity row.
- **Card replacement sends no key of the owner's.** Allocations and returns pass the request's `Idempotency-Key` to the issuer. `ReplaceCard` does not: the issuer answers a repeated key with the same card and no number, so a replay would leave the gateway holding a card whose number it never saw. The gateway's own idempotency (ADR 0024) makes the request run once, and the interface takes no key, so the Drizzle adapter (task A4.5) must mint a fresh `Idempotency-Key` for each `ReplaceCard` call. The recovery from a lost onboarding reply also needs a new card, not the old one.
- **A top-up or a card replacement locks the agent's link, not the agent.** The request reads the agent without a lock and holds the link row `for update` through the issuer call. A disconnect or a close waits for it, and the sync pass skips the link, but `budget.Reserve` (which locks the agent row) is not held up, so a slow issuer never stalls the agent's payments. Onboarding still holds the agent row, as the agent has no card yet.
- **No new setting for the loop:** it runs every 30 seconds. **No new dependency.**

## Considered Options

- **A fixed body, then sync (chosen)** against **the body built from the current rules, with a conflict handled on retry.** The issuer's conflict answer carries no agent ID and the interface has no lookup, so the second option has no way to recover.
- **A stored copy of the first body, committed even when the attempt failed (rejected).** It needs the failed request to answer 2xx so the row survives, which would store that reply under the owner's key and replay it for ever. The fixed body needs no storage.
- **Call the issuer inside the handler for a freeze (rejected).** The gateway's freeze would not yet be visible, and a commit that failed after the issuer froze would leave the two the wrong way round. After the commit the order is exact and testable.
- **Raise `rules.version` on a freeze (rejected).** The version is part of the agent's public reply and means rule changes; a second marker keeps both honest.
- **Pass the owner's key to `ReplaceCard` too (rejected).** A replay would return the same card without its number, which the gateway cannot use.
- **Lock the agent row for a top-up (rejected).** It would hold every payment of that agent, wallet payments included, for up to one issuer call (10 seconds).
- **A gate inside the pay flow rather than `budget.Reserve` (rejected for now).** `Reserve` already holds the agent row lock and the rules it compares against, so the check there cannot see a stale version.

## Consequences

- The issuer's agent and its opening allocation are created before the gateway commits. A gateway that dies between the two leaves an issuer agent with no link until the owner repeats the request. A committed intent row and a recovery pass would close it.
- A hook that meets a pass of the loop holding the same link skips it, so the issuer's freeze can lag by up to 30 seconds. The gateway is frozen during that time.
- A freeze takes the time of one issuer call before the reply when the issuer is slow (at most 10 seconds). The gateway is already frozen by then.
- A retry whose opening allocation differs from the lost first attempt is `409 issuer_conflict`; the owner repeats the first amount.
- A connection that is `broken` or `removed` is not synced; linking a new pair restores it, and the loop then catches up.
- The Drizzle adapter's agent calls are not built yet (task A4.5), so the production gateway offers no issuer for connecting agents: the connect, disconnect, money and card routes answer 404 and the loop has nothing to do. Everything runs against the fake.
- Spec delta: card replacement sends no key of the owner's (the adapter mints its own), and a request that calls the issuer for an agent locks the link row, not the agent row.
- Spec delta: onboarding does not send the agent's rules in the first call (it sends the smallest limits, then syncs).

## Revisit if

Owners connect agents without watching the reply (add the committed intent and a recovery pass), the issuer adds a lookup by external reference, or a freeze at the issuer must not wait on a slow call (move the hook to a queue).
