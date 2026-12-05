---
status: accepted
---

# Stored idempotency replies are kept 24 hours, then swept

Picked by Claude on Denton's delegation, 2026-12-05. It settles the follow-up ADR 0014 left for this task and amends ADR 0024's "rows are kept with no sweep yet".

A stored reply to a create or rotate call holds the agent key in the clear (sealed in the database, opened on replay). Until now it was kept for ever, so anyone with a stolen owner token who knew an idempotency key and the exact body could read a live agent key back without rotating it.

## Decision

- **A stored reply can be replayed for 24 hours.** `api.IdempotencyRetention` is 24 hours, counted from the time the key was claimed.
- **A sweep deletes older rows.** The gateway runs `api.RunIdempotencySweep` every hour. It deletes the rows whose `created_at` is older than the window, using the injected clock (`api.SweepIdempotency`, one query). A request still in flight holds an uncommitted row, which the delete cannot see, and a committed row always has its reply, since the claim and the reply commit together.
- **A key used again after the window is a new request.** The same key and body then runs the handler again: a create makes a second agent. That is the usual meaning of an expiring key, and 24 hours is far longer than a client retries.
- The sweep stops with the other background jobs, before the pool closes.

## Considered Options

- **A 24-hour window with an hourly sweep (chosen)** against **clearing only the reply and keeping the claim.** Keeping a claim with no reply would make a late retry answer an error that cannot be fixed, instead of running.
- **Dropping the reply of key-bearing routes right after the first read** against **a window.** A client that lost the first reply would then have no way to get its agent back; the window keeps the retry the middleware exists for.
- **A database job** against **a goroutine in the gateway.** There is only one gateway process and no scheduler in the stack.

## Consequences

- A replay after 24 hours is not a replay. Clients that retry a day later must expect a new object.
- The hourly sweep is not instant: a row can outlive its window by up to an hour.
- A key rotation of the JWT key still makes older keys conflict instead of replay (ADR 0024); the sweep removes them in the end.
- A replay of a row right at the 24-hour edge can race the sweep: if the delete commits between the claim finding the row and the read of its reply, the read finds nothing and the client gets a 500. A client retrying at exactly that moment retries again and gets a new request. Accepted.
