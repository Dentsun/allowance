---
status: accepted
---

# make smoke runs Drizzle and Pour as its own Compose project and joins it by one network

Picked by Claude on Denton's delegation, 2026-12-06. Amends [ADR 0031](0031-combined-setup-builds-sibling-repos.md); builds on [ADR 0007](0007-combined-scenarios-check-twice.md), [ADR 0033](0033-shop3-compose-override-and-its-e2e-tag.md) and [ADR 0037](0037-drizzle-adapter-and-a-drizzle-shaped-fake.md).

## Context

ADR 0031 has this repo's Compose build Shop3 and Drizzle and Pour from the sibling folders. Shop3 joins that way (ADR 0033). Drizzle does not fit the same mould:

- Its stack is five Compose files (Postgres, Kafka, Temporal, its services and the migrations), and its `make up` writes a key file (`.env.services`, two random keys) and passes it to Compose. Extending each service here would copy that wiring and break each time Drizzle's files change.
- Its Postgres is a service called `postgres`, like this repo's. In one Compose project the two names clash; renaming one means overriding every database URL that names it.
- `make smoke` needs only two of its services by name: the gateway calls `accounts-api`, and the gateway and Shop3 call `network-sim` (the acquirer). Card authorizations then flow inside Drizzle.

## Decision

- **Drizzle runs as its own Compose project** (`drizzle-and-pour`), started and stopped by its own make: `make -C $(DRIZZLE_DIR) up STACKS="postgres kafka temporal services"`. `DRIZZLE_DIR` defaults to `../drizzle-and-pour`. Its `.env.services` key file is written in that folder (it is git-ignored there).
- **One external bridge network, `allowance-smoke`, joins the two projects.** `make smoke` creates it, attaches Drizzle's `accounts-api` and `network-sim` containers to it under those names (`docker network connect --alias`), and `deploy/compose/compose.smoke.yml` puts this repo's `gateway` and `shop` on it beside their own network. No `postgres` is on it, so each side's `postgres` still resolves to its own.
- **`compose.smoke.yml`** points the gateway's issuer at `http://accounts-api:8090`, its payment provider `network-sim` at `http://network-sim:8091`, and Shop3's acquirer at network-sim. The connection check runs every 2 seconds.
- **The steps of `make smoke`:** build `drizzlectl` from `DRIZZLE_DIR` into `bin/`; start Drizzle with its ledger's invariant check every 5 seconds; join the network; `make up` with the Shop3 and smoke files; warm the card path with `drizzlectl scenario approved-tap`; run the issuer suite against Drizzle (build tag `smoke`); run the card scenarios with their smoke-only checks (build tags `e2e shop3 smoke`). The scenario runner funds each owner's account with `drizzlectl fund`, as ADR 0031 says.
- **`make smoke-down`** runs `make down` here, `make down` in `DRIZZLE_DIR` and removes the network, each step even when an earlier one fails.
- **The trial balance check reads Drizzle's ledger metrics** (`:9102/metrics`): it waits two invariant intervals after the last movement, then needs `ledger_invariant_ok 1` and no failure counted.

## Considered Options

- **A separate project joined by one network (chosen).** Drizzle is run exactly as its own repo runs it, the name clash cannot happen, and this repo copies none of Drizzle's settings.
- **`extends` every Drizzle service into this repo's Compose, as for Shop3.** Rejected: five files and a generated key file to mirror, and `postgres` would need renaming across every URL.
- **Compose `include` of Drizzle's files.** Rejected: the included services share the project, so the `postgres` clash stays, and the key file still has to be made first.
- **Reach Drizzle through the host (`host.docker.internal`).** Rejected: it depends on Docker Desktop's host name, and the published ports are bound to 127.0.0.1, which a container cannot reach on Linux.

## Consequences

- `make smoke` needs Drizzle's checkout at `DRIZZLE_DIR` and Shop3's at `SHOP3_DIR`; from a git worktree both must be given as absolute paths. The target stops at once with a clear line when either is missing.
- Drizzle's project name and host ports are fixed by its own repo, so `make smoke` must never run beside another Drizzle stack or Drizzle's Docker suite.
- A Drizzle change that renames `accounts-api` or `network-sim`, or moves their ports, breaks this setup, and is found here.
- The observability stack is not started. Checked in Drizzle's source: no service depends on the collector, and its OTLP exporters connect lazily and only log a failed export.
- Memory: the `mem_limit` values add up to about 7.9 GiB for the long-running containers (Drizzle and Pour 6 GiB, this stack 1.1 GiB, Shop3 768 MiB), under the 12 GB budget; at start the two contract deploy jobs add 1 GiB for a short while, and Drizzle and Pour's setup jobs, which have no limit, run briefly. The `docker stats` figure is to be recorded in the README on the first full run.

## Revisit if

Drizzle publishes images, a third repo has to join the same network, or the memory figure no longer fits the 12 GB budget.
