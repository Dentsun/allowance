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

### Implementation note

- The ETag is the quoted hex SHA-256 of the normalized, sorted host list joined by newlines, so the same set in another order or case has the same tag, and a change to a limit, a category or the freeze leaves it as it is. `If-Match` takes one tag, a comma-separated list or `*`.
- The check runs after the agent row lock and the read of the list, before the patch is validated or anything is written, including a freeze in the same request. The 412 reply is not stored under the `Idempotency-Key`, so the key can be used again.
- The request fingerprint of the `Idempotency-Key` covers the method, path, query and body, not headers. A repeat with the same key and body replays the first reply even when its `If-Match` is stale by then, which is what a retry after a lost reply needs.
- The `PATCH` reply carries no `ETag`, because a replayed reply keeps only its status and body. A client reads the agent again for the next tag.
