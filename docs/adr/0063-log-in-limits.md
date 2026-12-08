---
status: accepted
---

# Log-in limits

Picked by Claude on Denton's sprint-5 delegation, 2026-12-07. It supersedes in part [ADR 0056](0056-rate-limits.md), whose line "Login is not limited here" it replaces, and uses that ADR's limiter.

## Context

The hosted gateway is public. ADR 0056 limited sign-up and agent calls but left log-in open. Every log-in hashes a password with argon2id, so an open log-in lets one client burn CPU and guess passwords for a known email at full speed.

## Decision

- **Two limits on `POST /v1/sessions`,** one per client address and one per normalized email. Each is its own `ratelimit.Limiter` with its own bounded map, so an email spray that fills the email map cannot block the address limiter. Both are apart from the sign-up limiter, so a sign-up never spends log-in allowance and the reverse.
- **One variable, `ALLOWANCE_LOGIN_PER_HOUR`,** default 20, 1 to 1,000,000. The burst equals the hourly count, as sign-up's does, and the value serves both limiters. Local Compose raises it to 1000, because every local test shares one address.
- **Where each runs.** The address limit is a middleware in front of the idempotency step, the same one sign-up uses (`limitAddress`). The email is only in the body, so the email limit runs in the handler, right after the email is normalized and before the owner is read or any password is hashed.
- **The refusal** is `429` with `Retry-After`, reason `too_many_logins` and the sentence "Too many log-in attempts. Try again later." It is the same for both limits and for a known and an unknown email, so a `429` never says whether an email is registered, and a refused attempt hashes nothing and takes no database connection.
- **The log-in page shows the 429** with its sentence and `Retry-After`. The sign-up page's own log-in, when refused, still sends the new owner to the log-in page.

## Considered Options

- **Two separate limiters, address and email (chosen).**
- **Sharing the sign-up bucket (rejected).** The sign-up page logs in right after it creates the owner, so that log-in would spend sign-up allowance, and a sign-up-limited address could no longer log in.
- **Limiting on the web `/login` page (rejected).** The page calls the API in process, so the attempt would count twice.

## Consequences

- Anyone can lock one known email out of log-in for up to an hour by failing it 20 times. It is a demo, and that cost is accepted.
- The limits live in the process, like ADR 0056's, so the gateway stays at one replica.
- Behind a proxy the address limit is right only when the proxy passes the client's address and is listed in `ALLOWANCE_TRUSTED_PROXIES`.
