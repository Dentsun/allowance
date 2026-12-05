---
status: accepted
---

# REST API skeleton and the generator runtime pin

Picked by Claude on Denton's delegation, 2026-12-05.

The owner-facing REST API needs a contract, generated server code, one error shape and a way to keep one owner out of another owner's data. This ADR also settles the Go-version question that ADR 0012 left open.

## Decision

- **Contract first.** `internal/api/openapi.yaml` is OpenAPI 3.0.3 (the generator does not read 3.1 reliably). `make gen` runs `oapi-codegen` v2.9.0 with `models` and `chi-server` and writes `internal/api/openapi.gen.go`, which is committed. `make check-gen` fails when the committed file differs from a fresh run.
- **Runtime pinned at `github.com/oapi-codegen/runtime` v1.8.0.** v1.9.0 and v1.9.1 declare `go 1.26.0`. The generator's `strict-server` output calls `runtime.JSONMarshalWrite`, which exists only from v1.9.0, so it does not build against v1.8.0. Without `strict-server`, the generated code uses only `BindStyledParameterWithOptions` and the `types` package, both in v1.8.0, and the module stays on Go 1.25.4. Handlers are plain `net/http` methods on a struct that implements the generated `ServerInterface`. This amends the runtime line of ADR 0012 (v1.9.1) and closes the open issue in its Consequences.
- **`github.com/google/uuid` v1.6.0** is the UUID type for sqlc and the API. IDs come from Postgres 18 `uuidv7()`.
- **Errors** are `{"reason": ..., "message": ...}`. The message is a fixed sentence written by the gateway, never text from a library, the database or a seller. Reasons: `invalid_request`, `unauthorized`, `invalid_credentials`, `not_found`, `method_not_allowed`, `email_taken`, `idempotency_conflict`, `request_too_large`, `not_implemented`, `internal_error`. Causes of a 500 are logged with `slog`, never a body, token, password or `Authorization` header.
- **Deny by default.** A bearer-token guard runs on every `/v1` route except `POST /v1/owners` and `POST /v1/sessions`. A missing header, a wrong scheme, a malformed token, a bad signature, a wrong algorithm, an expired token, a wrong issuer and a subject that is not a UUID all give the same 401 `unauthorized` with `WWW-Authenticate: Bearer`.
- **Owner scoping (P6).** For a path under `/v1/agents/{id}` or `/v1/purchases/{id}` a middleware checks that the ID belongs to the caller. An unknown ID, a malformed ID and another owner's ID all answer the same 404 `not_found`, so a caller cannot tell which IDs exist. One table lists the rules, and a test fails when a new `{id}` route has none. Handlers still filter every query by owner.
- **Reserved routes.** The agent and purchase routes are in the contract with their IDs, the idempotency header and the responses 401, 404 and 501. Each answers 501 `not_implemented` with a body (the generated `Unimplemented` type answers with none). Later tasks add their schemas and replace the stubs.
- **Middleware runs in a chi group**, in this order: body limit (1 MiB, 413 `request_too_large`), guard, scope, idempotency (ADR 0024). The generated wrapper binds parameters before `ChiServerOptions.Middlewares` run, so a missing header would answer 400 where an unauthenticated caller must get 401. A group middleware runs after route matching, so it still sees the route pattern and the `{id}` value.

Docs read 2026-12-05: https://pkg.go.dev/github.com/oapi-codegen/runtime and https://github.com/oapi-codegen/oapi-codegen (generated output inspected), https://pkg.go.dev/github.com/google/uuid.

## Considered Options

- **Runtime v1.8.0, no strict server (chosen).** Keeps Go 1.25.4 and the same pin as Shop3 and Drizzle and Pour.
- **Move the module to Go 1.26 to use runtime v1.9.1 and the strict server.** Rejected: it changes the Go version of the build images and of the other repos' shared pins, for typed handler signatures that plain handlers do without.
- **Hand-written routing and types.** Rejected: the contract and the code would drift.
- **Authenticate in `ChiServerOptions.Middlewares`.** Rejected: those run after parameter binding, so the status codes would be wrong.

## Consequences

- Handlers read the request body and write the reply themselves. A strict server could be adopted later, with a new ADR, when the runtime allows it on this Go version.
- Generated code does not enforce `minLength` or `maxLength`; the middleware and handlers check them.
- Every new `{id}` route needs a scope rule, and a test per resource shows that another owner gets 404.
