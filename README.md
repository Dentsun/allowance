# Allowance

A spending gateway for AI agents. An owner creates an agent, the agent gets its own USDC wallet, and the owner can connect a card issuer to give it a card as well. The agent pays through the gateway's MCP tools. The gateway enforces the owner's rules and keeps every key and card number away from the model.

> Status: repository skeleton. The design is written; no service code yet. Testnet only, no real cards or money.

## What it will do

- **Wallet payments:** every agent has a wallet. It pays x402 sellers in USDC by signing a one-time authorization. The wallet never needs gas.
- **Card payments (optional):** connecting an issuer adds a sub-account and a card to an agent. The agent pays card checkouts by handing the gateway a checkout session ID; the gateway swaps the card for a one-time, bounded payment token and never shows the card to the model.
- **Owner rules, checked outside the model:** allowed sellers, a per-purchase cap, a daily limit across both funding sources, an expiry, freeze and key rotation.
- **Any MCP client:** the same tools work with Claude Desktop, Claude Code, a scripted runner for tests, or an LLM runner for demos.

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
