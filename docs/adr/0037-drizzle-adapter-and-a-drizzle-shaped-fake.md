---
status: accepted
---

# The Drizzle adapter, a Drizzle-shaped fake server, and three suite adjustments

Picked by Claude on Denton's delegation, 2026-12-06. Builds on [ADR 0007](0007-combined-scenarios-check-twice.md), [ADR 0028](0028-issuer-interface-and-reduced-rule-sync.md), [ADR 0034](0034-issuer-connections.md) and [ADR 0035](0035-onboarding-sends-a-fixed-body-and-the-gateway-freezes-first.md).

## Context

Until this change only the in-memory fake implemented `issuer.Issuer`. The Drizzle client in `internal/issuer/drizzle` could verify a pair and read the account, and the gateway offered no issuer for agents. Four questions were open:

- **How the gateway check reaches a fake issuer.** ADR 0007 asks for each issuer scenario (B10 to B21) to pass a gateway check against fakes in `make test-e2e`, against the Compose gateway. The gateway binary must not carry test code.
- **Expiry.** The suite's `SyncRules` case expected a sync with no expiry to clear the stored one. Drizzle can move an agent's expiry but never remove it, and ADR 0035 sends the expiry once and never changes it.
- **Revocation.** The suite expects every call after `Revoke` to be refused, tokens already issued included. Drizzle's accounts-api checks only a token's signature and expiry, so a revoked client's token works until it expires, at most 15 minutes later.
- **A pair without the scope.** Drizzle has exactly one client scope, `agents`, and refuses a client created with none, so the suite's `NoScope` pair cannot be made there. Drizzle also closes an agent in a job that runs once a minute, longer than the suite's 10-second wait.

## Decision

1. **The adapter implements the whole interface over Drizzle's REST routes.** One request helper sends the bearer token and, when given, an `Idempotency-Key`, and maps the answer:

   | Answer | Sentinel |
   | --- | --- |
   | the expected 2xx | success |
   | 400 | `ErrInvalidRequest` |
   | 401 | `ErrBroken`, and the cached token is dropped |
   | 403 | `ErrMissingScope` |
   | 404 | `ErrNotFound` |
   | 409 `idempotency_conflict` | `ErrConflict` |
   | any other 409 | `ErrInvalidState` |
   | 422 `insufficient_funds` | `ErrInsufficientFunds` |
   | any other 422 | `ErrInvalidRequest` |
   | anything else, a timeout, or an unreadable 2xx | `ErrUnavailable` |

   The rules for the calls:

   - The reason is compared with fixed strings and never printed. An error names only the method, the path and the status.
   - There is no retry.
   - `Verify` reads the account with the same fresh token it used for `/v1/me`.
   - `Onboard` accepts 201 and 200. A 200 (a repeat) carries no number, so the agent comes back with no card and the gateway asks for a new one.
   - `SyncRules` sends only the two limits, and the expiry when there is one. The merchant and MCC lists are never sent: Drizzle replaces a list with what it is given, so an empty one would wipe a rule the owner set there.
   - `Allocate` and `Return` refuse a sub-cent or zero amount before any request.
   - `ReplaceCard` mints a fresh key per call (ADR 0035).

   The gateway wires one client into linking, the connection check and the agent links when `ALLOWANCE_ISSUER_DRIZZLE_URL` is set.
2. **The fake gains an HTTP handler in Drizzle's shape (`fake.Handler`).** It serves:

   - the ten routes the adapter uses, with Drizzle's status codes and `{reason, message}` refusals;
   - opaque tokens that last 900 seconds;
   - test hooks under `/fake/v1/`: create an owner, add a pair to an account, revoke a pair, fund an account, set an agent's card outcome, and read an account or an agent.

   A new binary, `cmd/fakeissuer`, serves it as the Compose service `fake-issuer` (`deploy/compose/compose.fake-issuer.yml`, port 8095), and `make test-e2e-shop3` points the gateway's real Drizzle adapter at it. The same handler lets `TestDrizzle_PassesSuiteAgainstTheFake` run the adapter through the whole suite in every `make test`, with no Docker.
3. **Suite: a nil expiry in `SyncRules` leaves the issuer's expiry as it is.** The suite's case now expects the earlier expiry to be kept, and the fake keeps it. This matches what ADR 0035 already does; it is not a weaker check.
4. **Suite: `Env.CloseWithin`** is how long an offboarded agent may take to reach `closed`. Zero keeps 10 seconds; the smoke run sets 90 seconds for Drizzle's one-minute closing job.
5. **Suite: `Env.Revoke` must refuse tokens already issued.**
   - The fake server refuses a revoked client's token at once.
   - Against Drizzle, the smoke suite builds the adapter on a fake clock. Its `Revoke` deletes the API client and then moves that clock on 15 minutes, so the token cache fetches a new token and gets 401.
6. **Suite: the smoke `NoScope` pair is the working pair behind a test reverse proxy.** The proxy removes `agents` from the token reply's `scope`. `Outage` makes the test proxy in front of the working pair answer 503.

## Considered Options

- **A Drizzle-shaped fake served as its own container (chosen)** against:
  - **running the scenarios in process with the fake injected** (an integration test). That moves the gateway check out of `make test-e2e`, against ADR 0007, and needs the Shop3 double that is private to the `internal/purchases` tests.
  - **a fake mode inside the gateway binary.** That ships test code in the production binary.
  - **smoke only.** That leaves the gateway check undone.
- **Card nil on a repeated `Onboard` (chosen)** against **a card with an empty number.** The links package asks for a new card only when the card is nil, so an empty number would be sealed and paid with.
- **A proxy for the scope-less pair (chosen)** against **a change to Drizzle** to allow a client with no scope. That is a change to another repo for a test.

## Consequences

- The issuer suite runs three times: against the fake in process, against the adapter and the fake server (`make test`), and against a running Drizzle (`make smoke`, `TestDrizzle_PassesSuite`).
- A revoked Drizzle pair keeps working for card payments through cached tokens until the next connection check marks the connection `broken`. The check uses a fresh token, so it fails at once. From then on every card payment declines as `no_funding_source`, because `pay_checkout` refuses a connection that is not active. The default check interval is 5 minutes, within B21's 15.
- The fake server's hooks hand out key pairs in their replies. That is test data in memory; the service is published on 127.0.0.1 only and runs only in the test stack.
- The fake server ignores a repeated `Idempotency-Key` on `ReplaceCard`; the adapter never repeats one.

## Revisit if

- Drizzle starts checking tokens against revocation. The smoke `Revoke` would then not need the clock.
- Drizzle adds a second client scope, or a way to make a client with none.
- An issuer other than Drizzle is added; the fake server would then need that issuer's shape too.
