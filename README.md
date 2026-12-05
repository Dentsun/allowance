# Allowance

A spending gateway for AI agents. An owner creates an agent, the agent gets its own USDC wallet, and the owner can connect a card issuer to give it a card as well. The agent pays through the gateway's MCP tools. The gateway enforces the owner's rules and keeps every key and card number away from the model.

> Status: early. The design is written, the gateway migrates its own database, owners can sign up, log in and read or change their profile over a REST API, owners can create, change, freeze, rotate the key of and close agents (each with its own wallet key, stored encrypted), the rules and the check-and-reserve step that decides whether an agent may spend (the pay flow uses it), a wallet that reads its token balance and signs x402 payments, the pay flow (a payment is made at most once per request ID and a 30-second reconciler settles stuck ones), the purchase read routes, an MCP endpoint for agents (`get_budget`, `pay_x402`, `list_purchases`), a sample x402 seller, and a mock USDC token on the local chain. Testnet only, no real cards or money.

## What it will do

- **Wallet payments:** every agent has a wallet. It pays x402 sellers in USDC by signing a one-time authorization. The wallet never needs gas.
- **Card payments (optional):** connecting an issuer adds a sub-account and a card to an agent. The agent pays card checkouts by handing the gateway a checkout session ID; the gateway swaps the card for a one-time, bounded payment token and never shows the card to the model.
- **Owner rules, checked outside the model:** allowed sellers, a per-purchase cap, a daily limit across both funding sources, an expiry, freeze and key rotation.
- **Any MCP client:** the same tools work with Claude Desktop, Claude Code, a scripted runner for tests, or an LLM runner for demos.

## Run it locally

You need Go 1.25.4, Docker, `make` and `bash`.

```bash
make tools   # once: sqlc, goose, oapi-codegen and golangci-lint into ./bin
make up      # Postgres, Anvil (with the mock USDC deployed), the gateway and the sample seller, all waited on
make down    # stop everything and delete the database volume
```

| Service | URL or address (127.0.0.1 only) |
| --- | --- |
| Gateway | `http://127.0.0.1:8081` (`/healthz`, `/readyz`); run outside Compose it binds `127.0.0.1` unless `ALLOWANCE_HTTP_HOST` says otherwise |
| Postgres | `127.0.0.1:5433`, user, password and database `allowance` |
| Anvil (local chain) | `http://127.0.0.1:8546` |
| Sample x402 seller | `http://seller:8080/nft/{id}`, on the Compose network only (no host port); 1.50 USDC, see [`examples/seller`](examples/seller/main.go) |
| Mock USDC (6 decimals, open mint, EIP-3009) | `0x5FbDB2315678afecb367f032d93F642f64180aa3` on Anvil, deployed by `make up`; see [`contracts/`](contracts/README.md) |

Checks, all run locally before a pull request:

- `make lint`
- `make test`
- `make test-contracts` (the Solidity tests, run in a Docker image)
- `make test-int` (runs `make test-contracts`, then starts Postgres in a container)
- `make test-e2e` (runs `make up` first; run `make down` afterwards)

[`env.example`](env.example) lists the variables that override the ports, the gateway's bind address, the database URL and the chain, and the secrets and token address the gateway requires.

## The gateway

At start the gateway applies its database migrations and exits if it cannot reach or migrate the database. `ALLOWANCE_JWT_KEY` and `ALLOWANCE_MASTER_KEY` are required (at least 32 bytes each, no default in code; `make up` uses local-only values). `ALLOWANCE_TOKEN_ADDRESS` (the one token it pays in) is required too, and `ALLOWANCE_CHAIN_RPC_URL` and `ALLOWANCE_CHAIN_ID` default to the local Anvil; the RPC URL may hold a provider key and is never logged. `ALLOWANCE_SELLER_HTTP_HOSTS` (default empty) lists the seller host names that may be called over plain `http`; every other seller needs `https`, and there is no implicit localhost (`make up` sets it to the sample seller, `seller`). The master key seals wallet private keys and stored request replies; lose it and the wallet keys are unreadable. The REST contract is [`internal/api/openapi.yaml`](internal/api/openapi.yaml); `make gen` regenerates the server code from it.

| Route | What it does |
| --- | --- |
| `POST /v1/owners` | Sign up with an email and a password. Public |
| `POST /v1/sessions` | Log in and get a token that works for 15 minutes. Public |
| `GET /v1/owners/me` | Read the signed-in owner |
| `PATCH /v1/owners/me` | Set or clear the delivery address |
| `POST /v1/agents` | Create an agent with a name, rules (`per_purchase`, `daily`, `any_seller`, `blocked_categories`, `allowed_sellers`) and an optional expiry. The reply holds its wallet address and its `alw_` key, **shown once** |
| `GET /v1/agents`, `GET /v1/agents/{id}` | Read agents with their rules and status (the key prefix, never the key) |
| `PATCH /v1/agents/{id}` | Merge rule changes, replace the allowed sellers, freeze or unfreeze |
| `POST /v1/agents/{id}/key` | Rotate the key: the old one stops working at once, the new one is shown once |
| `DELETE /v1/agents/{id}` | Close the agent: its key stops working, its rows and wallet key stay |
| `GET /v1/agents/{id}/purchases` | List an agent's purchases, newest first (`limit` 1 to 100, default 50) |
| `GET /v1/purchases/{id}` | Read one purchase with its status, reason, the rule and numbers that declined it, and the stored detail (never the signed payment) |

Every route except sign-up and login needs `Authorization: Bearer <token>`. Every POST, PATCH and DELETE needs an `Idempotency-Key` header (1 to 255 visible ASCII characters, 0x21 to 0x7E, no spaces), except login. Sign-up keys share one namespace, so send a random key such as a UUID. Repeating a request with the same key and the same body returns the first reply, and the same key with a different body is `409 idempotency_conflict`. Errors look like `{"reason": "...", "message": "..."}`. One owner never sees another owner's agents or purchases: those IDs answer `404 not_found`.

## The agent tools (MCP)

Agents connect to `/mcp` over Streamable HTTP with their own key as the bearer token (`Authorization: Bearer alw_...`). It is not part of `/v1`: no owner token, no `Idempotency-Key`. A missing, unknown, rotated-away or closed-agent key is `401` with a `WWW-Authenticate: Bearer` challenge before any MCP message is read; a frozen or expired agent still connects and is declined later with a reason. The server keeps no session, so a rotated key stops working on the next call.

| Tool | Input | Returns |
| --- | --- | --- |
| `get_budget` | none | The wallet address, its available and reserved USDC, the rules (per-purchase cap, daily limit, spent today, whether any seller is allowed (`any_seller`) or which hosts are (`allowed_sellers`), blocked categories, expiry, frozen) and `card` (`{"connected": false}` until an issuer is linked) |
| `pay_x402` | `url`, `request_id`, optional `method` and `body` | `approved`, `declined` with a reason and a retry flag, `paid_no_delivery`, `expired`, `pending` or `free`; the seller's reply is in `seller_response`, cut at 32 KB. There is no amount, payee or address input |
| `list_purchases` | optional `limit` (1 to 50, default 20) | The agent's own purchases, newest first |

Seller text is data: the `pay_x402` description says so, and nothing the gateway writes (`message`, `reason`) contains it. Failures are tool errors with fixed sentences. The choice of SDK and the auth design are in [ADR 0019](docs/adr/0019-mcp-server.md).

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
