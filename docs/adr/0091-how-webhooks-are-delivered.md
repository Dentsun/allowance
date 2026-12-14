---
status: accepted
---

# How webhooks are delivered: a leased outbox, a guarded client and a signed body

Decided by Claude while planning stream 2 of the open tool, approved by Denton 2026-12-13. Amends ADR 0083: the gateway, not the owner, makes the webhook secret. Amends ADR 0043 for the webhook client only: it is not traced. Amends ADR 0049: activity gains a third kind, `purchase`.

## Context

ADR 0083 says events are written in the same transaction as the purchase change and delivered as signed webhooks, retried for 24 hours. It leaves open what an event carries, how the secret is made, how a send is kept away from internal addresses, and how two gateways share the work.

## Considered Options

- **Owner-chosen secret.** Rejected: its strength is not guaranteed. The gateway makes it, as it does agent keys.
- **Checking the webhook's address once, when the owner sets it.** Rejected: a name can resolve to a public address at set-up and to an internal one at send time. The check runs on every connection.
- **Holding a database transaction open during a send.** Rejected: a slow receiver would hold a connection for up to ten seconds per event.

## Decision

**What an event is**
- Types, by the status the purchase reaches: `purchase.awaiting_confirmation`, `purchase.approved`, `purchase.declined`, `purchase.expired`, `purchase.paid_no_delivery`, `purchase.refunded`. A confirmation that runs out is `purchase.declined` with the reason `confirmation_expired`; `purchase.expired` is a payment that expired. Moves to `reserved` or `paying` write no event. The database allows one event per purchase and type.
- The payload is the purchase's own fields (ID, agent, task, seller host, rail, source, amount, currency, status, reason, payment reference, order ID, times, and `confirm_by` while waiting) and the rule that declined it, with its values. It is built for events, not taken from the API's purchase reply, and never carries the seller's reply, which can echo the request body and with it the owner's delivery address.

- Each event also writes an activity row of kind `purchase`, in the same transaction, so the activity stream shows it. Like every activity row it is written through the redacting `tasks.Record`.

**Settings**
- `PUT /v1/webhook {url}`, `GET /v1/webhook` and `DELETE /v1/webhook`, and the same through `allowancectl webhook set|show|remove`. Each owner has at most one webhook. The pages get no webhook form in this stream: they show waiting purchases themselves.
- The URL is `https` (`http` only when `ALLOWANCE_ENV=local`), with a host, no user info and no fragment.
- Every `PUT` makes a new secret: `whsec_` and 32 random bytes in base 62, like an agent key. It is in that reply only and sealed at rest. As with an agent key, a replay of the same `PUT` under the same idempotency key returns the same reply until the idempotency sweep removes it.
- In hosted mode all three calls reply `503 webhooks_off`.
- An event is scheduled for delivery only if the owner has a webhook when it is written. The URL and the secret are read at send time, so pending events follow a changed webhook. Removing the webhook gives up its pending events.

**The guarded client**
- The webhook sender has its own HTTP client: no proxy, no redirects, a 10-second timeout, and no tracing (no `otelhttp` transport and no `traceparent` header), so the URL never reaches a span and nothing about the gateway reaches the receiver.
- Outside a local environment, the dialer's `Control` hook checks the address actually dialed, after unmapping IPv4-mapped IPv6. It refuses anything that is not global unicast (loopback, link-local, multicast, unspecified), private ranges, `0.0.0.0/8`, `100.64.0.0/10`, `64:ff9b::/96` and `2002::/16`. The seller, issuer and chain clients legitimately reach private hosts and are not changed.

**Signature**
- Header `Allowance-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256 of "<unix seconds>.<body>">`, signed at send time. The HMAC key is the bytes of the secret as shown. Also `Allowance-Event-Id` and `Allowance-Event-Type`, which are not signed.
- The body is `{id, type, created_at, data: {purchase}}`.
- A receiver should reject a `t` more than 5 minutes old, compare the HMAC in constant time over the exact bytes received, and ignore an `id` it has seen.

**Delivery**
- A job runs every 5 seconds. One statement claims a due row: it raises `attempts` and sets a one-minute lease. The send runs outside any transaction, and the statements that record its result match on that attempt number, so a send whose row was claimed again records nothing. A claim whose lease lapsed with no result counts as a failed attempt.
- A row is due only when every earlier event of its purchase, by creation time and ID, is delivered or given up. Each pass sends every due row, up to 8 at once and at most 2 for any one owner, so one owner's slow receiver cannot take every slot.
- A 2xx reply is success. Any other reply (a redirect included, since none is followed) or a transport error is retried.
- Gaps between attempts, each from the previous attempt: 1 minute, 5 minutes, 25 minutes, 2 hours, then every 6 hours. No attempt is made later than 24 hours after the event; the row is then given up.
- Times come from the gateway's clock, so tests drive the schedule with a fake clock. Gateways sharing one database are assumed to agree within seconds.

## Consequences

- Delivery is at least once. A receiver ignores an event ID it has seen.
- Two gateways on one database never send a row at the same time. A row is sent again only if its lease lapses with no result recorded.
- A later event of a purchase can wait behind a failing earlier one for up to 24 hours.
- The webhook secret and URL never reach logs, error text, trace spans, tool results or activity rows. The end-to-end secret scan checks for the secret.
- A read route for past events, and a webhook form on the pages, are left for later.
