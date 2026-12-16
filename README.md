# Allowance

A spending gateway for AI agents: each agent gets its own wallet and its owner's rules, and cannot spend past them.

> ⚠️ **Experimental and not audited.** It uses test money by default. Real money is possible only through an explicit setting, `ALLOWANCE_REAL_MONEY`, and whoever runs the gateway holds the keys and carries the risk.

## What it is

Allowance sits between an AI agent and the things it buys. Each agent has its own USDC wallet for paying x402 sellers, and the owner can connect a card issuer so the same agent can also pay card checkouts. The owner sets the rules: a cap per purchase, a daily limit across both funding sources, which sellers the agent may pay, expiry and freeze. The agent talks to the gateway over MCP with its own key.

The model never supplies an amount, a payee, a card number or an address. A payment takes a URL or a checkout session ID, and the rest comes from the seller's own offer and the owner's record. Wallet keys and card numbers stay inside the gateway.

## What it can do today

- **Pay x402 sellers from a per-agent wallet.** The gateway checks the rules, reserves the amount and signs an EIP-3009 USDC authorization, so the wallet needs no gas.
- **Pay card checkouts (optional).** Connect an issuer (Drizzle and Pour is the first) and each agent gets a sub-account and a card. The gateway swaps the card for a one-time token bound to one merchant, session and amount, and sends it only to a payment provider the operator has listed.
- **Enforce the owner's rules outside the model.** Per-purchase cap, one daily limit that counts wallet and card together, allowed sellers, blocked categories, expiry, freeze, key rotation and closing.
- **Pay once, however often a request is retried.** Each check and reservation runs in one Postgres transaction. A retry returns the first result. A reconciler settles stuck payments from what the chain says and never resends one.
- **Send the owner's checkout profile to the shop.** The owner saves a name and delivery address once. The gateway sends it to the shop only after the rules pass, so the model never handles the address.
- **Run tasks with limits.** An owner queues a goal, or the agent opens one. Each task has a step, time and cost limit, and shows what it spent and what its model calls cost.
- **Keep a live, redacted activity log.** One row per tool call, insert-only, with keys, tokens and card numbers removed.
- **Show it in pages.** Sign-up, agents, one page per agent with a "Left to spend today" strip, wallets, a connections page (the card issuer link when one is configured, and the webhook unless the gateway is hosted), and a profile page when a card issuer is configured. They work without JavaScript.
- **Run an agent from your own Claude.** The agent page has a "Run this agent" panel with the commands to point Claude Code at the gateway, so the gateway needs no model key.
- **Withdraw and refund.** The owner can withdraw USDC from an agent's wallet. Shop refunds are read back from the shop.
- **Three ways in.** A REST API for owners, the pages, and `allowancectl`, a terminal client. Agents use MCP.

## How it works

Allowance reaches a card issuer and a shop through their public APIs. Neither is needed to run it: the local stack has a sample x402 seller and a fake issuer.

```mermaid
flowchart LR
    Agent["AI agent (MCP client)"] --> Allowance["Allowance<br/>spending gateway"]
    Allowance -- "checkout sessions, x402" --> Shop3["Shop3<br/>storefront"]
    Allowance -- "sub-account API, card tokens" --> Drizzle["Drizzle and Pour<br/>card issuer processor"]
    Shop3 -- "acquirer API" --> Drizzle
```

Both payment paths run the same check-and-reserve step before any money moves.

**Paying an x402 seller.** The seller names a price and a payee. The gateway checks them against the rules and the owner's record, reserves the amount, signs an authorization from the agent's wallet and sends it with the request.

```mermaid
sequenceDiagram
    participant A as Agent (MCP client)
    participant G as Gateway
    participant X as Seller (x402)
    participant D as Postgres
    A->>G: pay_x402(url, request_id)
    G->>X: request the URL with no payment
    X-->>G: 402 with the price and the payee
    G->>D: reserve the amount (rules, balance, daily limit)
    G->>D: check the agent is still active
    G->>G: sign an EIP-3009 authorization
    G->>X: request the URL again with the payment
    X-->>G: 200 with the seller's reply
    G->>D: settle the purchase, write the activity row
    G-->>A: approved, seller_response
```

**Paying a card checkout.** The gateway reads the shop's checkout session, reserves the total, sends the owner's profile to the shop, then swaps the card for a one-time token and completes the session. The agent sees the outcome, never the card.

```mermaid
sequenceDiagram
    participant A as Agent (MCP client)
    participant G as Gateway
    participant S as Shop (checkout session)
    participant P as Payment provider
    participant D as Postgres
    A->>G: pay_checkout(shop_url, checkout_session_id)
    G->>S: read the checkout session
    G->>D: reserve the total (rules and daily limit)
    G->>D: check the agent is still active
    G->>S: update the session with the owner's buyer and address
    G->>P: one-time token for this merchant, session and amount
    G->>S: complete the session with the token
    G->>D: record approved or declined, write the activity row
    G-->>A: status, reason, retryable
```

The full call-by-call versions, with the failure paths, are in [`docs/reference.md`](docs/reference.md#how-a-payment-works).

## Quick start

Git and Docker are the only requirements (Docker Compose 2.20 or newer; not Go, `make` or `bash`).

1. Clone the repository:

   ```bash
   git clone https://github.com/Dentsun/allowance.git
   cd allowance
   ```

2. Run the quick start:

   ```bash
   docker compose run --rm --build quickstart
   ```

   `--build` rebuilds the images on every run from the code you have checked out, and a service that is already running is restarted when its image changed, so the same command works after pulling new code. The first run builds the images from source and takes a few minutes. It starts Postgres, a local test chain with a mock USDC, the gateway and a sample seller, then prints a funded test agent (a $5 wallet, $1.50 per purchase, $10.00 a day, the sample seller only) and the command that connects an MCP client to it.

3. Paste the printed `claude mcp add` line into your terminal, start Claude Code and give it the printed prompt. It buys an NFT from the sample seller for $1.50. Or open the printed login URL and sign in with the printed email and password, and watch the purchase on the agent's page. Any MCP client works: see [`docs/clients.md`](docs/clients.md).

4. Stop and delete everything, the database included:

   ```bash
   docker compose down -v
   ```

Each run of the quick start prints a new owner and a new agent. To switch Claude Code to a newly printed agent, run `claude mcp remove allowance` first, because the name is taken. To change a port or another setting for the quick start, put it in a `.env` file in the repository root (or in your shell): Compose reads the `.env` of the folder you run it from, so the one in `deploy/compose/` only serves the `make` targets. The settings are in [`env.example`](env.example). Contributors build and test with `make`; the services, the checks and the tests are in [`docs/development.md`](docs/development.md).

## Hosted demo

A public hosted demo is the next phase and nothing is deployed today. The pieces exist and can be rehearsed on your machine: `make test-e2e-hosted` runs the hosted configuration on Compose, and `make k3d-check` and `make k3d-demo` run it on a local k3d cluster. See [`docs/development.md`](docs/development.md#hosted-demo) and [`docs/demo.md`](docs/demo.md).

## Part of a three-project ecosystem

Each project runs alone. Connecting them is configuration.

| Project | Role |
| --- | --- |
| **Allowance** (this repo) | The spending gateway: agent wallets, owner rules, the MCP tools and the pages |
| [Drizzle and Pour](https://github.com/Dentsun/drizzle-and-pour) | A card issuer processor: real-time card authorization, clearing, USDC settlement and treasury. Allowance's first issuer: it provides agent sub-accounts, cards and API clients |
| [Shop3](https://github.com/Dentsun/shop3) | A storefront for AI agents: goods in USD by card through checkout sessions, and NFTs in USDC over x402 |

## Documentation

- [`docs/reference.md`](docs/reference.md): the payment flows, REST API, agent tools (MCP), settings, tasks, runner and issuer interface.
- [`docs/development.md`](docs/development.md): the local stack, checks and tests, testnet by hand, the hosted demo, Kubernetes and the repository rules.
- [`docs/clients.md`](docs/clients.md): connect Claude Code, Claude Desktop or another MCP client.
- [`docs/demo.md`](docs/demo.md): a walk through the hosted demo, and what it is not.
- [`docs/acceptance.md`](docs/acceptance.md): the scenarios and safety properties, each with a test.
- [`DECISIONS_AND_ARCHITECTURE.md`](DECISIONS_AND_ARCHITECTURE.md), [`docs/adr/`](docs/adr/README.md) and [`GLOSSARY.md`](GLOSSARY.md): the system as built, every decision, and the terms.

## Licence

Apache-2.0. See [LICENSE](LICENSE).
