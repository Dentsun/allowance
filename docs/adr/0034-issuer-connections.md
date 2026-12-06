---
status: accepted
---

# Issuer connections: the issuer URL comes from configuration, and the route is scoped by name

Picked by Claude on Denton's delegation ("pickforme"), 2026-12-06. Builds on [ADR 0008](0008-issuer-connection-checked-every-five-minutes.md) and [ADR 0028](0028-issuer-interface-and-reduced-rule-sync.md).

## Context

An owner links a Drizzle account by pasting an API client's ID and secret (`PUT /v1/issuer-connections/drizzle`). The gateway checks the pair with the issuer before it saves anything, keeps the secret sealed, and re-checks the link in the background. Five things were not settled by the earlier ADRs:

- Where the issuer's address comes from. Whatever it is, the gateway sends the client secret to it.
- Which account to use when the client's customer has several. `GET /v1/me` returns a list, and the table holds one `issuer_account_id`.
- How a route addressed by a name, not a UUID, gets an owner scope. The scope middleware reads a UUID from `{id}` and answers 404 for anything else, and a test fails for any parameterised `/v1` route with no rule.
- What the check does inside the idempotency transaction, and what the background check does when an owner links a new pair while it runs.
- What may be changed or removed while agents are connected through the link.

## Decision

- **The issuer's base URL is the operator's, not the owner's.** `ALLOWANCE_ISSUER_DRIZZLE_URL` (an `https` URL, or `http` when `ALLOWANCE_ENV` is `local`; no credentials, query or fragment) is stored with the connection when it is linked. The request body holds only the client ID and the secret, and a body with a `base_url` is refused. With the variable unset the issuer is not offered: linking answers 404 and no check runs (a connection saved earlier stays readable and removable). The adapter follows no redirect and ignores proxy settings.
- **The account is the one `GET /v1/me` returns, and only if it returns exactly one.** None or several is refused with `account_not_single`, and nothing is saved.
- **A route keyed on a name has its own rule shape.** A scope rule now names the path parameter it reads. The rule for `/v1/issuer-connections/{issuer}` reads `issuer` and passes only a known issuer name, because the row key is (the owner from the token, the name) and every query takes the owner from the token: another owner's connection cannot be named. The test that every parameterised route has a rule is unchanged and passes. Other routes keep reading a UUID from `{id}`.
- **The secret is sealed under its own keystore purpose, `issuer secrets`, bound to the owner and the issuer name** (not the row ID, so linking a new pair over the same row keeps the binding). It is in no reply and no stored idempotency reply, and a removed connection keeps an empty value.
- **The check runs before the first write.** `Verify` gets a fresh token, requires the word `agents` in the reply's `scope`, reads `GET /v1/me`, and is bounded by 10 seconds. Only then does the request write, so it holds no row lock while it waits. A refused or failed check rolls the transaction back: no connection row, and the idempotency key stays free for the corrected request. The replies are `connection_rejected`, `missing_scope` and `account_not_single` (422, repeating the request will not help) and `issuer_unavailable` (502, nothing issuer-written is repeated).
- **The token is cached until a minute before it expires, keyed on base URL, client ID and a hash of the secret.** A new secret never matches a token issued for the old one. `Verify` and the background check never use the cache, so a revoked client is noticed within the interval and not when its cached token runs out. A 401 on a cached token drops it.
- **The background check** runs at start and then every `ALLOWANCE_ISSUER_CHECK_SECONDS` (default 300, from 1 to 86400), one connection after the other, each bounded by 10 seconds. A 401 or a missing scope marks the connection `broken`; a pass sets `checked_at`; a timeout or a 5xx changes nothing. A broken connection is not checked again: linking a new pair restores it. Each mark applies only to the secret that was checked, so a pair linked while a check was running stays active.
- **Linking another account and removing are refused while an agent is still connected.** If any `agent_issuer_links` row of the connection is not `closed`, `DELETE` and a `PUT` that would change the account answer `409 connection_in_use`. Linking a new pair for the same account is allowed. `DELETE` marks the row `removed` and drops the sealed secret; the row stays because the links point at it. Linking again after a removal makes it active.

## Considered Options

- **A configured URL (chosen)** against **a `base_url` in the body.** The body form is what the owner-facing spec text suggests, and it would let one gateway serve owners on different Drizzle deployments. It also lets any signed-in owner make the gateway send a secret and a request to an address of their choosing, and the gateway then needs an allow-list or address filter to be safe. One configured URL has none of that and costs nothing while there is one issuer. Revisit when a second deployment is needed.
- **A scope rule that loads the owner's connection (rejected)** and **no rule, with an allow-list entry in the test (rejected).** The first cannot work for `PUT`, which creates the row. The second weakens the test that exists to catch a route with no scope.
- **Take the first of several accounts (rejected).** The main balance and every allocation would then depend on an arbitrary choice, and a later account could change it.
- **Check the connection after saving it (rejected).** A wrong secret would be stored, and the owner would see a connection that is already broken.

## Consequences

- The owner-facing spec text ("the connect form offers a default URL") differs: the URL is not the owner's to set. This is a spec delta.
- A link request takes up to 10 seconds of a database connection when the issuer is slow, because it runs inside the idempotency transaction.
- Onboarding inserts `agent_issuer_links` rows. It must lock the connection row (`for share`) in that transaction so a `DELETE` cannot slip in between the check and the insert.
- Nothing in `make test-e2e` links an issuer yet. How the Compose gateway reaches a fake issuer, and how a scenario fires its hooks, is open: the fake is in-process, and running it as a container needs its own ADR.
- A transient 401 from the issuer marks a connection broken for good until the owner links again. That matches the issuer's own contract (a 401 `invalid_client` is a wrong, unknown or revoked client).

## Revisit if

A second issuer, or a second Drizzle deployment, needs per-owner URLs; owners with several accounts at the issuer need to choose one; or the number of connections makes one-at-a-time checking too slow.
