---
status: accepted
---

# The pages read waiting purchases by status, and the webhook is set on the Connections page

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Amends ADR 0091.

## Context

Two things were left out of the pages when confirmations and webhooks were built.

- The "Waiting for your confirmation" panel is filled from the agent's newest 100 purchases. Rule declines count toward the 100, so on a busy agent a waiting purchase can fall off the panel while it still holds its reservation.
- Webhooks can be set only through the API and the CLI (ADR 0091).

## Considered Options

For the panel:
- **A status filter on the purchases list (chosen).**
- **A larger limit.** Rejected: it moves the edge without removing it.

For the webhook:
- **A section on the Connections page (chosen).** That page already lists what the gateway is connected to.
- **A page of its own.** Rejected: one small form.

## Decision

- `GET /v1/agents/{id}/purchases` takes an optional `status`. The panel asks for `awaiting_confirmation`; the purchases table keeps its own read.
- The Connections page gains a Webhook section: the current address and when it was set, a form to set or replace it, and a button to remove it. Setting one shows the secret once, on the page that follows, the way a new agent's key is shown. The section is absent in hosted mode, where webhooks are off.
- The two page routes that change the webhook ship with a duplicate-request test and a concurrent-request test, like every mutating route.

## Consequences

- The panel shows every waiting purchase of the agent, up to the list's limit of 100 waiting at once.
- The secret appears in one page response and nowhere else, as with an agent key.

## Amendment (build of the pages, 2026-12-16)

A gateway with no card issuer is the plain local stack, and it is where a webhook is most often set, so its pages keep the Connections page for the webhook alone: the link is in the rail, the page has no issuer element, and the routes that link a key pair, `/profile` and the card forms still answer 404 (ADR 0086, B22). A hosted gateway has webhooks off: with an issuer its Connections page has no Webhook section, and with none the page and the link are absent. The section also stays out of the page when the API answers `webhooks_off`.
