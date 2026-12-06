---
status: accepted
---

# Local ports that do not collide with the other two repos

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

Denton decided on 2026-12-04 to develop Drizzle and Pour, Allowance and Shop3 in parallel, so their local stacks often run at the same time. Each repo must still run alone. Drizzle and Pour publishes Postgres on 5432, Anvil on 8545, and Temporal's UI on 8080 (with Grafana, Prometheus and the OpenTelemetry collector on other ports), all on 127.0.0.1.

Allowance's Compose publishes on 127.0.0.1 only, with defaults that avoid Drizzle and Pour's and the sibling repo's ports (Shop3: 5434, 8547 and 8082):

| What | Default host port | Override |
| --- | --- | --- |
| Postgres | 5433 | `ALLOWANCE_PG_PORT` |
| Anvil | 8546 | `ALLOWANCE_ANVIL_PORT` |
| The gateway (MCP and REST) | 8081 | `ALLOWANCE_HTTP_PORT` |

Integration tests start their own containers on random ports (testcontainers), so they never collide. Anvil stays on 127.0.0.1 because it accepts `anvil_setBalance` and impersonation from anyone who can reach it. The combined setup (`make smoke`, in Allowance) runs one shared Anvil and picks its own ports.

## Considered Options

- **Fixed, distinct defaults with environment overrides (chosen).** Stable local URLs, and the three stacks run side by side. The same `${NAME:-default}` pattern Drizzle and Pour uses.
- **One shared Postgres for all three repos.** Fewer containers, but it couples the repos and breaks "each repo runs alone". Rejected.
- **Random host ports everywhere.** No collisions, but local URLs change on every `make up`. Rejected.

## Consequences

- Port numbers above are the ones to keep in sync across the three repos' docs.
- Memory: Allowance and Shop3 stacks are Postgres and Anvil (about 1 GB together); Drizzle and Pour's full stack runs its heavy checks one at a time within the 12 GB budget.
