---
status: accepted
---

# Hosted mode

Decided by Denton, 2026-12-07, for hosted mode and the model runner. The card rail and the fail-closed rules were picked by Claude under his instruction to pick open questions, and approved by Denton on the same day. Builds on [ADR 0019](0019-mcp-server.md), [ADR 0034](0034-issuer-connections.md), [ADR 0042](0042-llm-runner-model-interface-and-anthropic.md) and [ADR 0047](0047-follow-drizzles-sub-account-contract.md).

## Context

The gateway is to run as a public demo. A visitor signs up, connects an agent and drives it with their own MCP client. Three things must hold on that deployment. The operator's model key must never be read or spent for a visitor. A visitor's agent must reach only that visitor's money. The local stack has none of these limits: the operator's environment may hold a model key and run the runner, and its issuer and payment settings point at services the operator runs. A hosted gateway needs one switch that turns the hosted differences on, and that fails closed, so one missed check cannot give a hosted gateway a model key.

## Decision

- **One flag, `ALLOWANCE_HOSTED`,** a boolean that defaults to false and is read once in config. It is not a third value of `ALLOWANCE_ENV`. `local` and `production` keep their meaning for plain `http`, the runner and the defaults, and the flag composes with them.
- **Startup refuses, each with a plain sentence that never repeats a secret's value,** when the flag is set and either of these holds:
  - `ALLOWANCE_MODEL_API_KEY` is set. The variable is not read at all.
  - `ALLOWANCE_PUBLIC_URL` is missing, or is not an `https` URL. Plain `http` is allowed only when `ALLOWANCE_ENV` is `local`, the local rehearsal.
- **The LLM runner refuses first.** With the flag set, `--brain=llm` refuses before the CI check and before it reads any key, even when `ALLOWANCE_ENV` is `local`.
- **Visitors keep the card rail.** The hosted gateway points at the hosted Drizzle demo and at Shop3, as the local stack does, so `ALLOWANCE_ISSUER_DRIZZLE_URL` and `ALLOWANCE_PAYMENT_PROVIDERS` are allowed when hosted. Each visitor connects their own Drizzle demo account with a key pair. Card money on that demo is simulated. Nothing is shared between visitors.
- **The session cookie is always `Secure` when hosted,** whatever the request's TLS state. A TLS-terminating proxy hides TLS from the gateway, so the flag cannot come from the request.
- **Hosted pages.** The connections page offers the Drizzle issuer as it does locally, with the sentence "Connect your own account on the Drizzle demo; its card money is simulated." The sign-up page shows "This is a demo: wallets hold testnet USDC and card money is simulated." The agent page has a "Connect an MCP client" section (every agent's page has it as the "Run this agent" panel since [ADR 0075](0075-run-this-agent-panel.md)) with the MCP URL (`ALLOWANCE_PUBLIC_URL` plus `/mcp`), the name of the bearer header's environment variable (`ALLOWANCE_AGENT_KEY`) and a link to the client guide. The section never shows a key. The agent key is still shown once, at creation.
- **Agentic use is the visitor's.** Visitors drive their agents from their own MCP clients with their agent key. A hosted gateway runs no model on the server side.
- **The scripted demo agent is kept** on the hosted gateway. It needs no model key.
- **Hosted off by default.** Local and production behave as before.

## Considered Options

- **One flag that fails closed (chosen)** against **a third `ALLOWANCE_ENV` value.** A flag composes with `local` and `production`, and one missed `== "local"` check cannot open hosted mode to a model key.
- **Hosted with a model key set, runner on (rejected).** Visitors would spend the operator's key.
- **Wallet only, no card rail (rejected).** It would drop the three-system demonstration, and hosted card money is simulated, so no real money is at stake.
- **An `https` sample seller in Compose for the local rehearsal (rejected).** A certificate in the loop costs more than the rehearsal buys. The local rehearsal runs `ALLOWANCE_ENV=local` with the flag; production hosted sets `production`, which refuses plain `http` sellers.

## Consequences

- A hosted deploy has no model key and no LLM runner process.
- Card balances on hosted are bank-simulation money on the hosted Drizzle demo, and a visitor's card is that visitor's own demo account.
- The local rehearsal reaches the gateway over plain `http` on `127.0.0.1` with a `Secure` cookie. Browsers must accept `Secure` cookies on loopback for that rehearsal to log in. This is not yet verified; the hosted browser test is where it gets checked.
- The client guide the snippet links to is `docs/clients.md`. That file does not yet exist in this repo and is written with the client snippet.
