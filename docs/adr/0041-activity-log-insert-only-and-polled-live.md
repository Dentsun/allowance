---
status: accepted
---

# The activity log: insert-only by a trigger, redacted before insert, live by a polled event stream

Picked by Claude, approved by Denton with the sprint-3 plan, 2026-12-06. Builds on [ADR 0014](0014-keystore-signer-and-agent-keys.md) and [ADR 0040](0040-tasks-without-mcp-sessions.md).

## Context

The activity log records every tool call an agent makes, with its inputs and outputs, so the owner can see what the agent did and watch it live. Three questions:

- How to make the log append-only. The gateway connects to Postgres as `allowance`, which owns the table and is a superuser in Compose, so a revoked `UPDATE` or `DELETE` grant would constrain nothing.
- How to keep secrets out of it. Tool inputs and outputs can carry an agent key, a card number or a seller's text.
- How to push new rows to an owner's page without holding a database connection per viewer.

## Decision

- **A trigger refuses `UPDATE`, `DELETE` and `TRUNCATE` on `activity`.** It holds for the table owner as well, unlike a grant.
- **One redaction function.** Every input and output passes it before insert; no other path writes the table.
- **The live log is server-sent events that poll `activity` by id cursor once a second.** No `LISTEN/NOTIFY`.

## Considered Options

- **A trigger (chosen)** against **revoking the grants** (rejected: the gateway's role owns the table and is a superuser in Compose, so it bypasses them).
- **Polling by id cursor (chosen)** against **`LISTEN/NOTIFY` (rejected):** a listener pins one connection per viewer for as long as the page is open.

## Consequences

- A wrong row is never fixed in place; a correcting row is added. Retention and archiving are later work.
- The live log lags by up to a second, and each open page costs one indexed query a second.
- Any new field logged from a tool must go through the redaction function; the secret scan (P4) checks activity rows.
