---
status: accepted
---

# Rule edits carry an optional precondition on the allowed-seller list

Picked by Claude on Denton's delegation, confirmed by Denton with the sprint-6 plan, 2026-12-07. Builds on [ADR 0015](0015-rules-live-in-the-gateway.md), [ADR 0020](0020-api-cli-and-plain-pages.md) and [ADR 0024](0024-idempotency-keys.md).

## Context

`allowancectl allow-seller` reads the agent's whole allowed-seller list, adds one seller and writes the whole list back. Two such edits at once, or an edit from the CLI and a page, lose one of the sellers. The allowed-seller list is part of the owner's spending rules, so a lost edit changes where an agent may spend.

## Considered Options

- **An `ETag` on the agent and an optional `If-Match` on `PATCH` (chosen).** No new route, and existing clients that send no header keep working.
- **An add-seller endpoint.** Rejected: a new mutating route with its own idempotency key handling, for one CLI verb.
- **A version over the whole rules row.** Rejected: the CLI edits only the seller list, so a change to a limit would refuse an unrelated edit.

## Decision

- `GET /v1/agents/{id}` sends an `ETag`: a hash of the allowed-seller list.
- `PATCH /v1/agents/{id}` accepts an optional `If-Match` for that list. A mismatch answers 412 and writes nothing. The check runs under the agent's row lock in the same transaction as the write.
- `allowancectl allow-seller` sends the `If-Match` from the ETag it read. On 412 it re-reads and retries once, and the list it prints is unchanged.
- A request with no `If-Match` behaves as today, so the pages and any other client keep their behaviour.

## Consequences

- Two concurrent `allow-seller` runs both end up in the list.
- A page that writes the whole list without `If-Match` can still overwrite a concurrent edit. The pages are a follow-up, because the CLI fix does not depend on them.
- The ETag reveals nothing the owner cannot already read: it is a digest of a list the same response returns.
