---
status: accepted
---

# Go libraries and tools, pinned

Picked by Claude on Denton's delegation, 2026-12-05.

Allowance is one Go module (`github.com/Dentsun/allowance`, Go 1.25.4) for the gateway, the runner and the CLI. The runner is not a second language: one toolchain keeps every failure traceable by an agent. Each library below is pinned to an exact version, and where Drizzle and Pour already uses the same library the version is the same, so the repos upgrade together. Each version was checked with `go list -m` on 2026-12-05. The Chi, `pgxpool` and testcontainers Postgres module docs (linked below) were read the same day, because this task imports them. For every other library the docs are read by the task that first imports it.

| Library or tool | Version | What it is for | Chosen over |
| --- | --- | --- | --- |
| `github.com/jackc/pgx/v5` | v5.13.0 | Postgres driver and pool (`pgxpool`) | `database/sql` with `lib/pq`: the `database/sql` layer hides Postgres-native types and the pool's own health and lifecycle controls |
| `sqlc` | v1.31.1 | Typed Go from SQL queries | An ORM: hides the SQL that the check-and-reserve transaction depends on |
| `goose` | v3.30.2 | SQL migrations | `golang-migrate`: goose runs plain SQL files and is what Drizzle and Pour uses |
| `github.com/go-chi/chi/v5` | v5.5.0 | HTTP router for the REST API and health routes | The standard mux alone (no route groups or middleware chain), or a full framework (more than a small gateway needs) |
| `oapi-codegen/v2` | v2.9.0 | Server stubs and types from `openapi.yaml` | Hand-written handlers: the spec would drift from the code |
| `github.com/oapi-codegen/runtime` | v1.9.1 | Runtime helpers the generated code imports | Not optional with `oapi-codegen`. Its `go.mod` says `go 1.26.0` (see Consequences) |
| `testcontainers-go` and `modules/postgres` | v0.44.0 | A real Postgres per integration test, on a random port | Tests against the Compose stack (fixed ports, shared state), or mocks (cannot show row locks or transactions) |
| `pgregory.net/rapid` | v1.3.0 | Property tests, for the spending-limit invariants | `testing/quick`: frozen and not accepting new features, and its docs describe no shrinking of a failing input |
| `golangci-lint` | 2.15.0 | Lint, with `govet`, `staticcheck`, `errcheck`, `ineffassign`, `unused`, `gosec`, `bodyclose` and `sqlclosecheck` | `go vet` alone. No `depguard`: this is one service, so there are no package boundaries to enforce |
| `go.opentelemetry.io/otel` | v1.46.0 | Traces and metrics, next to `slog` for logs | Prometheus client alone: no traces |

**Docs:**
- pgx and `pgxpool`: https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool (read 2026-12-05)
- Chi: https://pkg.go.dev/github.com/go-chi/chi/v5 (read 2026-12-05)
- testcontainers-go and its Postgres module: https://golang.testcontainers.org/modules/postgres/ (read 2026-12-05)
- `sqlc`: https://docs.sqlc.dev
- `goose`: https://pressly.github.io/goose/
- `oapi-codegen` and its runtime: https://github.com/oapi-codegen/oapi-codegen
- `rapid`: https://pkg.go.dev/pgregory.net/rapid
- `golangci-lint`: https://golangci-lint.run
- OpenTelemetry Go: https://pkg.go.dev/go.opentelemetry.io/otel

**Imported by this task:** Chi, pgx and testcontainers (with its Postgres module). The rest are pinned now and first imported by the task that needs them, each with its own ADR if it adds a dependency not listed here.

**Tools** (`sqlc`, `goose`, `oapi-codegen`, `golangci-lint`) are pinned at the top of the Makefile and installed into `./bin` by `make tools`, not through a `go tool` directive, for the reason in ADR 0009. `sqlc`, `goose` and `oapi-codegen` need Go 1.26 to build, so `go install` downloads it (`GOTOOLCHAIN=auto`); they stay command-line tools and are never imported, which keeps the module on Go 1.25.4. `golangci-lint` is the official release binary, checked against checksums pinned in `scripts/install-golangci-lint.sh`.

**Container images** added by this task, all pinned to an exact tag (AGENTS.md rule 6):
- `postgres:18.7-trixie`, the Postgres service and the integration tests.
- `golang:1.25.4-bookworm`, the gateway image's build stage (`CGO_ENABLED=0`).
- `alpine:3.22.2`, the gateway image's runtime stage, run as a non-root user.

Anvil's image is in ADR 0009.

## Considered Options

- **Pinned libraries and `./bin` tools, matching Drizzle and Pour (chosen).** One version of each shared library across the three repos, and nothing installed globally.
- **A second language for the runner.** Rejected: a bridge between two toolchains makes failures harder to trace, and Go has an MCP SDK.
- **Pick each library when the task that needs it starts.** Rejected: the same choice would be made three times, once per repo, and drift.

## Consequences

- **Open issue:** `oapi-codegen/runtime` v1.9.1 and `oapi-codegen` v2.9.0 both declare `go 1.26.0`. The first task that imports the runtime (the REST API task) will raise this module's `go` line to 1.26.x, and the gateway image's build stage with it. That task must either record a superseding ADR for the Go version, or pin an older runtime that still builds on Go 1.25.4. This task changes neither pin.
- A version bump in Drizzle and Pour for a shared library is a prompt to bump it here and in Shop3.
- Each later dependency (the MCP SDK, `go-ethereum`) gets its own ADR in the task that first imports it. The `templ` tool is already recorded in ADR 0009 and joins `make tools` in the pages task that first uses it.
- The gateway image builds from a copy of `go.mod`, `go.sum`, `cmd/` and `internal/` only, and `.dockerignore` keeps local-only files out of every image.
