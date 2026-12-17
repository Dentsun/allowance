---
status: accepted
---

# Events carry a database sequence number: delivery orders by it, and past events are read by it

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Amends ADRs 0091 and 0093.

## Context

Events for one purchase go out in the order of their `created_at`, with the event ID as the tie-break (ADR 0091). `created_at` is the gateway's clock, read before the purchase row is locked. Two gateways whose clocks differ, or a clock that steps back, can give the later change the earlier time, and "approved" is then delivered before "waiting for confirmation".

A host app that was down also has no way to ask what it missed. ADR 0091 left a read route for past events for later.

## Considered Options

- **A sequence number from the database on every event (chosen).** Delivery orders by it, and the read route pages by it.
- **Keep clock order, and page the read route by time.** Rejected: the misorder stays, and a time cursor skips events that share a timestamp.
- **A counter per purchase.** Rejected: it orders one purchase's events but gives the read route no cursor across purchases.

## Decision

**The number**
- `events` gains `seq`, a `bigint` identity column with a unique index. The migration numbers existing rows in their current delivery order (`created_at`, then ID).
- Two changes to one purchase are compare-and-set on the purchase row, so the later change inserts its event after the earlier one committed. Within a purchase, `seq` order is therefore the true order.
- The claim statement orders by `seq` and holds an event back while an earlier event of the same purchase (a lower `seq`) is still scheduled and pending. The rules of ADR 0093 about which earlier events hold a later one are unchanged.

**The read route**
- `GET /v1/events?after=<seq>&limit=<n>` returns the owner's events with a `seq` above `after`, lowest first. `limit` is 1 to 100, default 50. Each event has the webhook body's fields plus `seq`.
- The reply carries `next_after`, the value to send next.
- A sequence number is handed out at insert, not at commit, so number 6 can be visible before number 5 exists. `next_after` therefore never moves past an event younger than ten seconds. A reader may be given an event twice and ignores an ID it has seen, which is already the rule for webhooks (ADR 0083). This is the same answer the activity stream gives to late commits (ADR 0069).
- The route works whether or not a webhook is set, and in hosted mode: it reads the owner's own rows and makes no outbound call.

**Two delivery fixes that ride along**
- A worker that finds nothing to claim runs the stale sweep before it gives up, so an event that passes 24 hours during a pass stops holding its purchase's later events in that pass.
- A waiting worker wakes on a short timer as well as when a send ends.

## Consequences

- `seq` is part of the public API. Its meaning (an order, with gaps allowed) must not change.
- Sequence numbers have gaps after a rolled-back transaction. Readers treat the number as an order, never as a count.
- An event committed more than ten seconds after it was numbered could be skipped by a reader. The gateway's database statements time out after five seconds, so this needs a stalled connection; a host app that must not miss it uses the webhook, which has no such window.
