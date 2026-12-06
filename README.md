# Allowance

A spending gateway for AI agents. An owner creates an agent, the agent gets its own USDC wallet, and the owner can connect a card issuer to give it a card as well. The agent pays through the gateway's MCP tools. The gateway enforces the owner's rules and keeps every key and card number away from the model.

> Status: early. The design is written, the gateway runs with health checks and the local chain has a mock USDC token; payments are not built yet. Testnet only, no real cards or money.

## What it will do

- **Wallet payments:** every agent has a wallet. It pays x402 sellers in USDC by signing a one-time authorization. The wallet never needs gas.
- **Card payments (optional):** connecting an issuer adds a sub-account and a card to an agent. The agent pays card checkouts by handing the gateway a checkout session ID; the gateway swaps the card for a one-time, bounded payment token and never shows the card to the model.
- **Owner rules, checked outside the model:** allowed sellers, a per-purchase cap, a daily limit across both funding sources, an expiry, freeze and key rotation.
- **Any MCP client:** the same tools work with Claude Desktop, Claude Code, a scripted runner for tests, or an LLM runner for demos.

## Run it locally

You need Go 1.25.4, Docker, `make` and `bash`.

```bash
make tools   # once: sqlc, goose, oapi-codegen and golangci-lint into ./bin
make up      # Postgres, Anvil (with the mock USDC deployed) and the gateway, all waited on
make down    # stop everything and delete the database volume
```

| Service | URL or address (127.0.0.1 only) |
| --- | --- |
| Gateway | `http://127.0.0.1:8081` (`/healthz`, `/readyz`); run outside Compose it binds `127.0.0.1` unless `ALLOWANCE_HTTP_HOST` says otherwise |
| Postgres | `127.0.0.1:5433`, user, password and database `allowance` |
| Anvil (local chain) | `http://127.0.0.1:8546` |
| Mock USDC (6 decimals, open mint, EIP-3009) | `0x5FbDB2315678afecb367f032d93F642f64180aa3` on Anvil, deployed by `make up`; see [`contracts/`](contracts/README.md) |

Checks, all run locally before a pull request:

- `make lint`
- `make test`
- `make test-contracts` (the Solidity tests, run in a Docker image)
- `make test-int` (runs `make test-contracts`, then starts Postgres in a container)
- `make test-e2e` (runs `make up` first; run `make down` afterwards)

[`env.example`](env.example) lists the variables that override the ports, the gateway's bind address and the database URL.

## Part of a three-repo project

| Repo | Role |
| --- | --- |
| [`drizzle-and-pour`](https://github.com/Dentsun/drizzle-and-pour) | The card issuer processor. Allowance's first issuer: it provides agent sub-accounts, cards and API clients |
| `allowance` (this repo) | The agent gateway |
| [`shop3`](https://github.com/Dentsun/shop3) | A storefront built for agents: card checkout and NFTs paid over x402 |

Each repo runs alone. Allowance needs neither of the others to run; connecting them is configuration.

## Repository rules

See [AGENTS.md](AGENTS.md) for the rules every change follows and [docs/adr/](docs/adr/) for the recorded decisions.

## Licence

Apache-2.0. See [LICENSE](LICENSE).
