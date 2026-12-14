---
status: accepted
---

# Webhook delivery: the next attempt time is the lease, and only scheduled events hold up later ones

Decided by Claude in the review of stream 2, task 2 (webhook delivery), 2026-12-13. Amends ADR 0091.

## Context

Building the delivery job showed three places where ADR 0091's wording, read literally, gives the wrong behaviour.

- **Order within a purchase.** ADR 0091 makes an event due only when every earlier event of its purchase is delivered or given up. An event written while the owner had no webhook is never scheduled, so it is never delivered or given up, and every later event of that purchase would wait forever.
- **The lease.** A flat one-minute lease would retry a claim that lapsed on the fourth attempt after one minute instead of two hours, and would not make a lapsed claim count as an attempt.
- **Giving up.** "No attempt later than 24 hours after the event" does not say when the row is marked given up.

The review of the same task added four more: more refused address ranges, a second URL check at send time, the cap counted per process, and a race between writing an event and removing the webhook.

## Considered Options

- **Use the next attempt time as the lease (chosen).** One column does both jobs; the shortest gap (1 minute) is longer than the 10-second send timeout, so two gateways still never send one row at once.
- **A separate lease column with a flat minute.** Rejected: a second clock to keep in step with the schedule, and a lapsed claim would jump the schedule.

## Decision

- An event holds up a later event of the same purchase only while it is scheduled and still pending. An event that was never scheduled holds up nothing.
- A claim raises `attempts` and sets the next attempt time to the claim time plus the gap for that attempt. That time is the lease: until it passes, no other claim can take the row. A claim that lapses with no result recorded counts as a failed attempt and waits the same gap.
- After a failed attempt whose next attempt would fall later than 24 hours after the event, the row is given up then (in the schedule, after the attempt at 20 hours 31 minutes). Each pass also gives up any pending row older than 24 hours, for a gateway that was down.
- The cap of 2 sends at once per owner, and 8 in all, holds per gateway process.
- The address check also refuses `fec0::/10`, `::/96`, `64:ff9b:1::/48`, `2001::/32`, `198.18.0.0/15`, `240.0.0.0/4` and `192.0.0.0/24`, which Go counts as global unicast.
- The URL rule is checked again at send time, so an `http` URL saved in a local environment is never sent from a production one.
- An event written in the same moment as the webhook's removal is never sent: either it sees no webhook, or the removal waits for the event's transaction (writing an event locks the webhook row against removal) and then gives it up.

## Consequences

- Every gap is at least one minute, including after a crash mid-send.
- Several gateways on one database allow 2 sends at once per owner each.
