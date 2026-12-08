---
status: accepted
---

# The activity stream re-reads a trailing two-second window

Picked by Claude on Denton's delegation, confirmed by Denton with the sprint-6 plan, 2026-12-07. Amends the live-stream part of [ADR 0041](0041-activity-log-insert-only-and-polled-live.md).

## Context

The live log polls `activity` once a second from an id cursor. Row IDs are uuidv7, so they sort by creation time, not by commit time. A row whose transaction commits after a newer row has already been sent carries an earlier ID than the cursor, and the next poll skips it. The viewer never sees that row until the page is reloaded.

## Considered Options

- **Re-read a trailing window (chosen).** Each poll starts from the cursor's timestamp minus two seconds and skips rows already sent. No schema change and no lock.
- **A commit-order sequence.** Rejected: a sequence value is assigned before the commit, so it is not commit order either.
- **An advisory lock on writers.** Rejected: it would serialize every activity write to serve a read.
- **Snapshot-based reads.** Rejected: more machinery than this table needs.

## Decision

- Each poll asks for rows after a uuid built from the cursor's millisecond timestamp minus 2000 ms, with the other bits zero.
- A bounded set of IDs already sent inside the window stops repeats. IDs that fall out of the window are dropped from the set.
- The query and the API do not change.

## Consequences

- A row that commits up to two seconds after a newer one is still delivered, once. The table is append-only (ADR 0041) and activity transactions are short, so the window covers the gap.
- Each poll reads a little more than before, still one indexed query a second per open page.
- A transaction that stays open longer than two seconds can still be missed by the live stream. A page reload shows it.
- Only an event whose row is newer than every row sent carries an SSE id. A late row carries none, so Last-Event-ID stays at the newest row sent and a reconnect never repeats rows.
- The window covers late rows within one connection only. A row that commits late across a reconnect (every five minutes, or after a network drop) with an ID before the resume point is not sent on the new stream. A page reload shows it.
- Each poll sends at most one page of new rows; it pages on only past rows it already sent.
