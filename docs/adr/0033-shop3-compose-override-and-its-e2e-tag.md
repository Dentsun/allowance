---
status: accepted
---

# Shop3 joins the stack through a Compose override, and its end-to-end test has its own build tag

Picked by Claude on Denton's delegation ("pickforme"), 2026-12-06. Works out [ADR 0031](0031-combined-setup-builds-sibling-repos.md) for the first task that needs Shop3.

## Context

Paying a Shop3 NFT needs Shop3 running next to the gateway, on the same Anvil and token. Shop3's own Compose file has its own Postgres, Anvil, contract deploy step and shop, with a public development wallet key in the shop's environment. The base stack must keep running alone, with nothing from the other repos (it is what `make up`, `make demo` and `make test-e2e` start), and `make test-e2e` runs every end-to-end test against it.

## Decision

- **`deploy/compose/compose.shop3.yml` is an override, not part of the base file.** It is layered on with `make up COMPOSE_EXTRA=deploy/compose/compose.shop3.yml`; `make down` takes the same variable. `COMPOSE` in the Makefile is a recursive variable so a target can set `COMPOSE_EXTRA` for the targets it depends on.
- **Shop3's services are taken from its Compose file with `extends`**, from `${SHOP3_DIR:-../../../shop3}`, so its settings, including the public development wallet key, are never copied into this repo. The override changes only what the shared stack needs: the token address (this repo's `MockUSDC`, through the same `x-mock-usdc` anchor as the base file, never on a line whose name holds `token`), the public URL `http://shop:8082`, and the database host.
- **Shop3's Postgres runs as `shop-postgres` with its own volume**, because the name `postgres` is this stack's. Shop3's Anvil is not extended, so there is one Anvil. The contract step runs after this repo's `token-deploy`, so `MockUSDC` is on the chain first and Shop3 deploys only `ShopNFT`.
- **The gateway's `ALLOWANCE_SELLER_HTTP_HOSTS` becomes `seller,shop`** in the override.
- **The end-to-end test that needs Shop3 has the build tag `shop3`** (`//go:build e2e && shop3`) and its own target, `make test-e2e-shop3`, which brings the stack up with the override. `make test-e2e` does not compile it. The lint configuration builds with all tags, so it is still linted.

## Considered Options

- **A second Compose file layered on the first (chosen).** The base stack is unchanged and the Shop3 services are Shop3's own.
- **Shop3 in the base file.** Rejected: every `make up` would build `../shop3` and need the sibling folder, and "nothing needs the other repos to run" would stop being true.
- **Copy Shop3's service definitions into the override.** Rejected: its wallet key and settings would be duplicated here and drift, and the secret scanner would flag the key.
- **`t.Skip` in the NFT test when Shop3 is absent.** Rejected: a skipped test reads as a pass, and skipping is not allowed in this repo.
- **Put the test in `make test-e2e` and make the override the default.** Rejected for the same reason as Shop3 in the base file.

## Consequences

- Running the Shop3 setup needs `../shop3` next to this repo, or `SHOP3_DIR`.
- Shop3's host ports (5434 and 8082, ADR 0010) are published too.
- `make test-e2e-shop3` leaves the stack up; stop it with `make down COMPOSE_EXTRA=deploy/compose/compose.shop3.yml`.
- A change to Shop3's Compose service names or environment can break the override, and the person who changes it finds out here.
- Drizzle's stack is added the same way later (ADR 0031).

## Revisit if

More than one override is needed at once, the sibling layout becomes a problem, or the combined stack moves to one file.
