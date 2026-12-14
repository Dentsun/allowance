---
status: accepted
---

# Agent locks are `for no key update`, so writing a row that points at an agent never waits on them

Decided by Claude in the review of stream 2, task 1 (purchase events), 2026-12-13. Amends ADR 0070.

## Context

Every purchase ending now writes an event and an activity row in the same transaction as the change (ADRs 0083 and 0091). Both rows point at the agent. PostgreSQL checks such a foreign key by taking a key-share lock on the agent row, and a key-share lock waits on `for update`.

The agent locks were `for update`. A settlement locks the purchase, then the reservation and the day's usage row, and then needs the agent row for the key check. A new purchase locks the agent first, then the same usage row. So a settlement racing the same agent's next purchase could deadlock. A settlement could also wait out its 5-second database timeout behind a purchase that holds the agent lock across a chain balance read, after the money had moved.

## Considered Options

- **The agent locks become `for no key update` (chosen).** That mode still excludes every other agent lock, but not a key check. Agent IDs never change, so nothing needs the stronger mode. Key rotation updates the unique `key_hash`, which raises the rotation's own lock to `for update` at the `UPDATE`; it then waits only for key checks already running, which never wait on it.
- **A settlement locks the agent first.** Rejected: one lock order everywhere, but a settlement would still wait behind the balance read and the issuer call.
- **No foreign key from events and activity to agents.** Rejected: it trades a lock problem for rows that can point at nothing.

## Decision

`LockAgent`, `LockAgentForOwner` and `LockAgentForRecovery` take `for no key update`. Every path that needs to keep others out of an agent still takes one of them, so the mutual exclusion between those paths is unchanged.

## Consequences

- ADR 0070 gave one reason for committing a link's intent through its own pool: in the request's own transaction, the intent's key check would wait on that request's agent lock. That wait no longer happens. The other reason stands: a burst of connects holding request connections would starve the pool.
- Rows that point at an agent without locking it (an MCP call's activity row, an event) no longer queue behind a held agent lock.
- `TestEvents_B26_EndingDoesNotWaitOnTheAgentLock` holds an agent lock while a settlement and an abandoned purchase end, and checks both finish.
