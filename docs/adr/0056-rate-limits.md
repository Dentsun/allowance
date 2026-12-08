---
status: accepted
---

# Rate limits

Superseded in part by [ADR 0063](0063-log-in-limits.md) (log-in).

Picked by Claude, approved by Denton, 2026-12-07. Builds on [ADR 0019](0019-mcp-server.md), [ADR 0024](0024-idempotency-keys.md) and [ADR 0053](0053-hosted-mode.md).

## Context

A public gateway can be flooded in two places. Sign-up hashes a password, and the hash holds a database connection while it runs. Agent calls on `/mcp` and the runner routes drive real payments. Both need a limit that a refused call cannot get around, that costs nothing when refused, and that one agent's burst cannot use against another agent.

## Decision

- **Sign-up is limited per client address.** The limit covers `POST /v1/owners` and `POST /signup`, with a default of 5 an hour and a burst of 5 (`ALLOWANCE_SIGNUP_PER_HOUR`). It runs before the idempotency transaction, so a refused sign-up holds no pool connection and does no database work. A refusal is `429` with `Retry-After` and the sentence "Too many sign-ups from this address. Try again later."
- **Agent calls are limited per agent ID,** on `/mcp` and `/runner/*`, after the key resolves. The default is 5 a second with a burst of 20 (`ALLOWANCE_AGENT_RPS`, `ALLOWANCE_AGENT_BURST`). An unknown key is `401` before any limiter runs. A refusal is `429` with `Retry-After` and a plain body, and it writes no activity row, because it never reached a tool.
- **The limiter is `golang.org/x/time/rate`,** promoted from indirect to direct in `go.mod`. It is already in the module graph at v0.15.0. Limiters live in process, in a bounded map with idle eviction after 10 minutes, and read time from an injected clock.
- **The client address** is `RemoteAddr`, unless the peer is in `ALLOWANCE_TRUSTED_PROXIES` (a comma list of CIDRs, empty by default). Then it is the rightmost `X-Forwarded-For` address that is not itself trusted. A malformed CIDR refuses startup. An untrusted peer's forwarded header is ignored.
- **Local Compose raises both limits:** sign-up to 1000 an hour, and agent calls to 50 a second with a burst of 200. Every local test and the scenario runner share `127.0.0.1`, so the production defaults would fail them. Production keeps the defaults.
- **Login is not limited here.** It is a backlog item.
- **One gateway replica is assumed.** The limiters are per process, so a second replica needs its own decision.

## Considered Options

- **`golang.org/x/time/rate` (chosen)** against **an own token bucket of about 80 lines (rejected).** A tested library already in the module graph is less code to trust.
- **Limiting after the idempotency transaction (rejected).** A burst of refused sign-ups would still hold pool connections while hashing passwords.

## Consequences

- Two gateway replicas would each allow the full limit, so the effective limit would double. The replica assumption is written down so a later change cannot miss it.
- Visitors behind one shared address share one sign-up allowance.
- A forwarded address counts only when it comes from a proxy the operator names. Set `ALLOWANCE_TRUSTED_PROXIES` wrongly and clients can choose their own address.
- Limit state is lost on restart. That is acceptable for a demo and is a known limit.
