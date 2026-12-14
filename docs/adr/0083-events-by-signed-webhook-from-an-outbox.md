---
status: accepted
---

# Events go out as signed webhooks, written in the same transaction as the change

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11. Adds to ADR 0041.

## Context

A host app must learn that a purchase is waiting for a confirmation, and how each purchase ended. The only feed today is the activity stream (ADR 0041), which an app must hold open and which shows nothing an app missed while it was down.

## Considered Options

- **Signed webhooks from an outbox table, plus the existing stream (chosen).**
- **The activity stream only.** Rejected: events are lost while the app is disconnected.
- **A message queue.** Rejected: a new service for a tool people run themselves.

## Decision

- Each owner may set one webhook URL and a secret.
- An event row is written in the same database transaction as the purchase change it reports, so no change is without its event and no event is without its change.
- A background job delivers the rows by HTTP `POST`. A failed delivery is retried with growing gaps for 24 hours. Delivery is at least once: every event carries an ID, and the receiver ignores an ID it has seen.
- Each delivery is signed with HMAC-SHA256 over a timestamp and the body, using the owner's secret.
- Events cover a purchase that starts waiting for a confirmation and every way a purchase ends.
- The same events appear on the activity stream.
- Owner-set webhooks are off in hosted mode, where a public visitor could point one at an internal address.

## Consequences

- The secret is sealed at rest and never returned after it is set.
- Events carry no key, card number or secret, like activity rows.
- A queue can be added later by reading the same table.
