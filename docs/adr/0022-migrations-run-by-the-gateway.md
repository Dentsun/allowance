---
status: accepted
---

# Migrations run by the gateway at start

Picked by Claude on Denton's delegation, 2026-12-05.

## Decision

- **The gateway applies its own migrations before it listens.** `db/migrations/*.sql` are embedded in the binary (`//go:embed`), and `migrations.Up` runs them with `github.com/pressly/goose/v3` v3.27.0 used as a library, through `pgx/v5/stdlib` `OpenDBFromPool`. The goose CLI v3.30.2 stays in `./bin` for writing migrations. This amends ADR 0012, which said goose is never imported: the library at v3.27.0 builds on Go 1.25.4 (v3.27.1 declares Go 1.25.7 and v3.28 and later need Go 1.26), so the module does not move.
- **Two starts cannot race.** goose runs under its Postgres session lock (30 attempts one second apart), so a second gateway waits for the first and then finds nothing to do. `Up` needs one free pool connection, so the pool must never have a single connection.
- **The gateway exits when it cannot migrate** (30-second limit), which changes the earlier behaviour, where it started with the database down and `/readyz` answered 503. In Compose the process exits non-zero and `make up` fails; the database is healthy before the gateway starts there.
- **One schema file, `00001_schema.sql`, holds every table of the data model**, including tables whose code arrives in later tasks. The tables are created now so that later tasks add code, not schema, and so the scope checks and tests can use real agent and purchase rows. Money columns are `bigint` micros and end in `_micro`. IDs default to Postgres 18 `uuidv7()`.
- **Test databases.** `internal/dbtest.New(t)` starts one `postgres:18.7-trixie` container per test binary (the testcontainers reaper removes it at exit), migrates a template database once, and gives each test its own database with `create database ... template ...`. Tests do not share rows and do not need the goose CLI.

Docs read 2026-12-05: https://pkg.go.dev/github.com/pressly/goose/v3 and https://pkg.go.dev/github.com/pressly/goose/v3/lock.

## Considered Options

- **goose as a library with embedded files (chosen).** The binary is self-contained and integration tests need no extra tool.
- **Run the goose CLI in a Compose step.** Rejected: one more container and ordering rule, and tests would still need a way to migrate.
- **Add the tables in the task that first uses each.** Rejected: many small migrations while the data model is already settled, and the scope checks would have nothing real to query.
- **Keep starting with the database down.** Rejected: a gateway that cannot migrate would serve a schema it does not match.

## Consequences

- A broken migration stops the gateway at start, which is the wanted outcome.
- Later schema changes are new numbered files; a file that has been applied is never edited.
- A migration that takes longer than 30 seconds fails a second concurrent start instead of making it wait.
