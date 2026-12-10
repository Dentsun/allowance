# Allowance

Allowance is a spending gateway for AI agents. Each agent gets its own USDC wallet for paying x402 sellers, and the owner can connect a card issuer so the same agent can also pay card checkouts. The owner sets the rules (a cap per purchase, a daily limit across both funding sources, which sellers an agent may pay, expiry, freeze). The agent talks to the gateway over MCP with its own key. Wallet keys and card numbers stay inside the gateway.

The design goal is that the model cannot spend past the owner's rules, whatever it is told. The amount, the payee and the address never come from the model: a payment takes a URL or a checkout session ID, and the amount and payee come from the seller's own offer and the owner's record. Each check and reservation runs in one Postgres transaction under the agent's row lock, so two purchases in flight cannot both pass a limit. Each payment request pays at most once, however often it is retried.

```mermaid
flowchart LR
    Agent["AI agent (MCP client)"] --> Allowance["Allowance<br/>spending gateway"]
    Allowance -- "checkout sessions, x402" --> Shop3["Shop3<br/>storefront"]
    Allowance -- "sub-account API, card tokens" --> Drizzle["Drizzle and Pour<br/>card issuer processor"]
    Shop3 -- "acquirer API" --> Drizzle
```

You can run the whole gateway on one machine with `make demo`: an agent pays a seller three times from a $5 wallet and is declined on the fourth. With an owner set first, the pages show that agent's rules, purchases and activity log (see [Run it locally](#run-it-locally)).

Status: testnet only, not audited, and no real cards or money. Nothing here needs the other two repositories to run; connecting them is configuration.

## What it does

- **Wallets for x402 sellers.** Every agent has a wallet. To pay a seller the gateway checks the rules, reserves the amount, and signs an EIP-3009 USDC authorization for the wallet, so the wallet never needs gas. The sample seller and Shop3's NFT sale both work this way.
- **Card checkouts (optional).** Connecting an issuer (Drizzle and Pour is the first) gives an agent a sub-account, an allocation of money and a card. To pay a shop's checkout session, the gateway swaps the card for a one-time token bound to that merchant, that session, that amount and four and a half minutes, and sends it only to a payment provider the operator has listed. The model sees the session and the outcome, never the card.
- **Owner rules, enforced outside the model.** A per-purchase cap, a daily limit that counts both sources together, allowed sellers, blocked categories, expiry, freeze, key rotation and closing.
- **Tasks with limits.** An owner queues a goal, or the agent opens one. Each tool call is one step against a step, time and cost limit, and every call writes one redacted row to an insert-only activity log the owner can watch live.
- **Three ways in.** A REST API for owners (`/v1`), plain HTML pages with no JavaScript needed for the forms (`/signup`, `/login`, `/agents`, `/wallets`, `/connections`), and `allowancectl`, a terminal client.

## Why it is technically interesting

- **Check and reserve in one transaction.** `internal/budget` checks frozen, expiry, seller, category, the per-purchase cap, the daily limit and the wallet balance behind the agent's row lock, then reserves the amount. Wallet and card purchases share one daily counter, so an agent cannot get past its limit by mixing sources. A property test runs random concurrent payments against the invariant.
- **Exactly-once payment without trusting the network.** The payment nonce is derived from the purchase ID, so a retry cannot sign a second payment. A reconciler finishes stuck payments by reading the token's `authorizationState` on chain and never resends one. Card completion retries once with the same key, and an unclear result is held, not released.
- **Idempotent REST.** Every POST, PATCH and DELETE takes an `Idempotency-Key`. The key is claimed in the same transaction as the change, a replay returns the first reply, and the same key with a different body is a conflict.
- **Secrets stay sealed.** Wallet keys and issuer secrets are sealed with AES-256-GCM under keys derived from the master key per purpose. Agent keys are stored as SHA-256 hashes and shown once. A secret scan runs over every tool reply, activity row and log line of an end-to-end run.
- **Decline reasons an agent can act on.** A fixed set of reasons, each with a retry flag. Seller and chain text is data and never reaches a reason or a message.
- **The same scenario runs three ways.** Scenario files in `scenarios/` drive the scripted runner, the end-to-end tests and the hosted demo. An LLM runner uses the same tools, and a test checks that the scripted runner, an outside MCP client and the LLM runner (with a fake model) leave the same purchases for the same task.

## Run it locally

You need Go 1.25.4, Docker, `make` and `bash`.

```bash
make tools   # once: sqlc, goose, oapi-codegen, templ and golangci-lint into ./bin
make up      # Postgres, Anvil with the mock USDC deployed, the gateway and the sample seller, all waited on
make demo    # make up, then scenario B4: an agent pays the seller three times and is declined on the fourth
make down    # stop everything and delete the database volume
```

`make demo` needs only Go and Docker: the generated page code is committed, so `make tools` and `make gen` are not needed first. It leaves the stack up.

To see the run in the pages, set an owner before you run the demo, then log in:

```bash
export ALLOWANCE_OWNER_EMAIL=you@example.com
export ALLOWANCE_OWNER_PASSWORD='a password of your own'
make demo
```

Open `http://127.0.0.1:8081/login` and sign in. `/agents` lists the demo's agents with their rules and balances, and an agent's page (`/agents/{id}`) shows the purchases with the reason for each decline and the activity log as it arrives. Without those two variables, the runner makes a throwaway owner that nobody can log in as.

| Service | URL or address (127.0.0.1 only) |
| --- | --- |
| Gateway | `http://127.0.0.1:8081` (`/healthz`, `/readyz`; the pages at `/signup`, `/login`, `/agents`, `/wallets` and `/connections`) |
| Postgres | `127.0.0.1:5433`, user, password and database `allowance` |
| Anvil (local chain) | `http://127.0.0.1:8546`, chain 31337 |
| Sample x402 seller | `http://seller:8080/nft/{id}` on the Compose network only (no host port); 1.50 USDC per NFT, see [`examples/seller`](examples/seller/main.go) |
| Mock USDC (6 decimals, open mint, EIP-3009) | `0x5FbDB2315678afecb367f032d93F642f64180aa3` on Anvil, deployed by `make up`; see [`contracts/`](contracts/README.md) |

Ports and the other settings can be overridden through [`env.example`](env.example).

## Checks

Run these locally before a pull request. CI runs the fast job on pull requests into `dev` and `main` and the Docker jobs on `main` or by hand (ADR 0066).

- `make lint` and `make test`: the unit tests, with no Docker.
- `make test-contracts`: the Solidity tests for the mock token, in a Docker image.
- `make test-int`: the integration tests (run after `make test-contracts`; they start Postgres in a container).
- `make test-e2e`: the end-to-end suite against `make up`. Run `make down` afterwards.
- `make test-e2e-shop3`: the card scenarios (B10 to B21) and the Shop3 NFT scenario, against Shop3 and a fake issuer that the gateway reaches through its real Drizzle adapter. Afterwards: `make down COMPOSE_EXTRA="deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml"`. Shop3 comes from `../shop3` (or `SHOP3_DIR`); from a git worktree, give an absolute path.
- `make test-e2e-hosted`: the hosted rehearsal (see [Hosted demo](#hosted-demo)). Afterwards: `make down COMPOSE_EXTRA=deploy/compose/compose.hosted.yml`.
- `make test-ui`: the browser tests of the pages, after `make up`. `make test-ui-headed` opens the browser.

### Browser tests of the pages

[`e2e/ui`](e2e/ui) holds Playwright specs for the sign-up, log-in, agents, agent, wallets and connections pages, and for the page policy: each page loads with no console error and no Content-Security-Policy violation (ADR 0054). Each test is a client of the running stack. It signs up a new owner with a random email, so tests share nothing.

- Needs Node 22 or newer and the Chromium build for Playwright 1.65.2 on the machine. Nothing here installs the browser. Install the pinned package once with `npm ci --prefix e2e/ui`.
- `ALLOWANCE_UI_URL` points the suite at another gateway (default `http://127.0.0.1:8081`).
- Traces, video and screenshots are off, because the agent key is shown once on a page and a recording would keep it.
- `npx --prefix e2e/ui playwright test --config e2e/ui/playwright.config.ts --list` lists the specs without a browser.

### The full check against Drizzle and Shop3

Before a release, by hand (ADRs 0006, 0007, 0038 and 0044): `make smoke` runs the issuer suite and the card scenarios B10 to B21 against the real stacks. Those are Drizzle and Pour's own services, with its Anvil, its `MockUSDC`, its trace store and its network simulator, started from `DRIZZLE_DIR` (default `../drizzle-and-pour`), and Shop3 on the same network simulator, from `SHOP3_DIR` (default `../shop3`). This gateway and its own Anvil run beside them, and the two chains stay separate. The three projects join on the Docker network `allowance-smoke`, and B18 reads the trace back from Drizzle's Tempo (`ALLOWANCE_TEMPO_URL`, default `http://127.0.0.1:3200`). From a git worktree, set both paths as absolute paths: `make smoke DRIZZLE_DIR=/path/to/drizzle-and-pour SHOP3_DIR=/path/to/shop3`.

`make smoke` refuses to start while a Drizzle and Pour database volume exists, since one left by another checkout keeps that checkout's migrations. `make smoke-down`, with the same two paths, removes both stacks, their volumes and the network. Do not run it beside another Drizzle and Pour stack: they share a project name and host ports. The stacks need about 10 GiB of memory in total.

### Testnet by hand

`make smoke-testnet` runs the gateway on Base Sepolia (chain 84532) with Circle's testnet USDC, and an agent buys one NFT from Shop3's Base Sepolia deployment (ADR 0011). It is never run in CI or by `make test-e2e`.

1. Export, from a git-ignored file, the variables in the testnet block of [`env.example`](env.example): `ALLOWANCE_CHAIN_RPC_URL`, `ALLOWANCE_CHAIN_ID=84532`, `ALLOWANCE_TOKEN_ADDRESS`, and for withdrawals `ALLOWANCE_RELAYER_KEY` (a fresh key funded with testnet ETH). The override puts the relayer key in the gateway container's environment, where `docker inspect` can read it: acceptable for a throwaway testnet key on your own machine, nowhere else.
2. `make up COMPOSE_EXTRA=deploy/compose/compose.testnet.yml`, then `allowancectl signup` and `allowancectl agent create`, and send the agent's wallet testnet USDC from the faucet. Set the delivery address with `PATCH /v1/owners/me` (`allowancectl` has no command for it).
3. Export `ALLOWANCE_TESTNET_SHOP_URL`, `ALLOWANCE_TESTNET_NFT` and `ALLOWANCE_TESTNET_AGENT_KEY`, then `make smoke-testnet`. It pays twice under one request ID and expects one payment.
4. Withdraw with `allowancectl agent withdraw <id> <address> 1.00 --key k1`, twice with the same key, and check one transfer on the explorer.

**`make down` deletes the database volume, and the sealed wallet keys with it.** Withdraw the agent's testnet USDC first, then `make down COMPOSE_EXTRA=deploy/compose/compose.testnet.yml`.

## Hosted demo

The hosted demo runs this gateway on a public address, `https://allowance.<your-host>`, with testnet money only: Base Sepolia's USDC, which has no value, and a card rail against a simulated issuer. Each new agent gets 2.00 testnet USDC from the faucet pool. The demo has no model key and no LLM runner, so visitors drive their agent with their own MCP client (ADR 0053). At 03:00 UTC the nightly reset sweeps the agents' wallets back to the faucet pool and rebuilds the database (ADR 0060). The reset refuses to run while the gateway answers, and nothing scales the gateway down yet, so an operator runs it by hand for now. At 03:10 UTC the CronJob `allowance-demo` runs the scripted demo agent, which signs up, waits for its faucet grant and reads its budget (ADR 0064). [`docs/demo.md`](docs/demo.md) walks through the demo and says what it is not.

To rehearse it on Compose, run `make up COMPOSE_EXTRA=deploy/compose/compose.hosted.yml` and `make down COMPOSE_EXTRA=deploy/compose/compose.hosted.yml` afterwards. The faucet's pool is Anvil's public account 9, which starts empty, so `make test-e2e-hosted` mints it the MockUSDC it needs. On a local k3d cluster, `make k3d-check` brings the hosted base up, and `make k3d-demo` runs the nightly script from your machine against it. It refuses any kubectl context that is not `k3d-*`.

## How a payment works

The two payment paths share the same check-and-reserve step and the same reconciler. The diagrams show the order of the calls in `internal/purchases`.

### Card checkout (`pay_checkout`)

```mermaid
sequenceDiagram
    participant A as Agent (MCP client)
    participant G as Gateway (pay_checkout)
    participant S as Shop (checkout session)
    participant P as Payment provider
    participant D as Postgres
    A->>G: pay_checkout(shop_url, checkout_session_id)
    G->>S: GET /v1/merchant (cached for an hour)
    G->>G: check the agent has a card link
    G->>D: check the owner's checkout profile is complete
    G->>S: GET /checkout_sessions/ID
    G->>G: the provider must be on the operator's list
    G->>D: reserve the total in USD micros (rules and daily limit)
    G->>S: POST /checkout_sessions/ID (buyer, fulfillment_details.address, purchase key)
    G->>S: GET /checkout_sessions/ID (ready, same total, handler and merchant)
    G->>P: one-time token for this merchant, session, amount, 4m30s
    G->>D: store the sealed token, purchase paying
    G->>S: POST /checkout_sessions/ID/complete (token, purchase key)
    G->>D: record approved or declined, activity row
    G-->>A: status, reason, retryable, payment_ref
```

A decline maps the card response code to one of the same reasons the rules use. After a retryable decline, the next call on the same session makes a new attempt (ADR 0036). A shop refund is read back by polling, not by a call from the shop (ADR 0046).

**Checkout profile.** Every card checkout ships goods, so each owner keeps one checkout profile: name, email, optional phone, two address lines (the second optional), city, region, postal code and a two-letter country. The owner edits it on the Profile page or with `PUT /v1/profile`. While a required field is empty, `pay_checkout` answers `profile_incomplete`, not retryable, with the missing fields named, before the session is read and before any card or token. With a complete profile, the gateway sends it to the shop as the ACP `buyer` and `fulfillment_details.address` only after the reservation, so a seller the owner did not allow, or a frozen agent, never receives it. The update is keyed by the purchase ID, and the session is read again before the token. The model never sees or sends the address: `get_budget` shows only `on_file` and the city and region goods ship to (ADR 0074).

### x402 payment (`pay_x402`)

```mermaid
sequenceDiagram
    participant A as Agent (MCP client)
    participant G as Gateway (pay_x402)
    participant X as Seller (x402)
    participant C as USDC chain
    participant D as Postgres
    A->>G: pay_x402(url, request_id)
    G->>X: GET /v1/merchant (cached for an hour)
    G->>X: request the URL with no payment
    X-->>G: 402 with the price and the payee
    G->>C: read the token's domain (bounded at 5 seconds)
    G->>D: reserve the amount in USDC micros (rules, balance, daily limit)
    G->>G: payee must match the owner's record or the descriptor
    G->>G: sign an EIP-3009 authorization (nonce from the purchase ID)
    G->>D: store the sealed payment, purchase paying
    G->>X: request the URL again with the payment
    X-->>G: 200 with the seller's reply
    G->>D: store the seller's reply on the paying purchase
    G->>D: settle approved, activity row
    G-->>A: approved, seller_response
```

If the seller never answers the second request, the reconciler reads the token's `authorizationState` after the payment's window and settles the purchase by what the chain says. It never resends a payment. The seller's reply is stored before settlement, so a purchase the reconciler settles keeps it, and an expired purchase's message names a seller refusal (ADR 0068).

## The gateway's settings

The gateway reads its settings from the environment. [`env.example`](env.example) lists them all, with the local values. The main ones:

| Variable | Default | What it does |
| --- | --- | --- |
| `ALLOWANCE_DATABASE_URL` | required | The Postgres database. Migrations run at start, and the gateway exits if it cannot migrate. |
| `ALLOWANCE_HTTP_HOST`, `ALLOWANCE_HTTP_PORT` | `127.0.0.1`, `8081` | Where the gateway listens. The container image listens on all addresses. |
| `ALLOWANCE_JWT_KEY`, `ALLOWANCE_MASTER_KEY` | required, 32 bytes or more | Session signing, and the key that seals wallet keys, issuer secrets and stored replies. Lose the master key and the sealed keys are unreadable. |
| `ALLOWANCE_CHAIN_RPC_URL`, `ALLOWANCE_CHAIN_ID` | local Anvil, `31337` | The chain. The RPC URL may hold a provider key and is never logged. |
| `ALLOWANCE_TOKEN_ADDRESS` | required | The one token the gateway pays in. |
| `ALLOWANCE_ENV` | `production` | `local` or `production`. Plain-http sellers and the other local-only settings need `local`. |
| `ALLOWANCE_SELLER_HTTP_HOSTS` | empty | Seller host names that may be called over plain `http`. Refused unless `ALLOWANCE_ENV` is `local` (ADR 0032). |
| `ALLOWANCE_ISSUER_DRIZZLE_URL` | none | Drizzle's accounts API. Unset, the Drizzle issuer is not offered. |
| `ALLOWANCE_ISSUER_CHECK_SECONDS` | `300` | How often each issuer connection is checked (ADR 0008). |
| `ALLOWANCE_PAYMENT_PROVIDERS` | none | `name=url` pairs: the only places a card may be sent. Unset, no card leaves the gateway (ADR 0036). |
| `ALLOWANCE_REFUND_CHECK_SECONDS` | `3600` | How often the shops' orders are read for refunds (ADR 0046). |
| `ALLOWANCE_TASK_MAX_STEPS`, `ALLOWANCE_TASK_MAX_SECONDS`, `ALLOWANCE_TASK_MAX_COST` | `30`, `300`, `0.50` | The defaults for a task, and the most an owner may set (ADR 0040). |
| `ALLOWANCE_RELAYER_KEY` | none | The key that pays gas for withdrawals. Unset, withdrawals run only on the local chain, through Anvil's unlocked account (ADR 0045). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | off | Where spans go (OTLP over HTTP). Every outbound call carries a `traceparent` either way (ADR 0043). |
| `ALLOWANCE_HOSTED`, `ALLOWANCE_PUBLIC_URL` | `false`, none | The hosted demo switch. Hosted, the gateway refuses to start with `ALLOWANCE_MODEL_API_KEY` set or without an `https` public URL (ADR 0053). |
| `ALLOWANCE_SHOP_URL` | none | The shop the agent page's "Run this agent" panel names for an owner's own MCP client; unset, the panel shows no shop line. The panel's gateway URL is `ALLOWANCE_PUBLIC_URL`, else the local address (ADR 0075). |
| `ALLOWANCE_FAUCET_KEY`, `ALLOWANCE_FAUCET_GRANT`, `ALLOWANCE_FAUCET_PER_DAY` | off, `2.00`, `50` | The testnet faucet, on only when hosted and the key is set. Each new agent gets one grant; the UTC day's grants are capped (ADR 0055). |
| `ALLOWANCE_SIGNUP_PER_HOUR`, `ALLOWANCE_LOGIN_PER_HOUR`, `ALLOWANCE_AGENT_RPS`, `ALLOWANCE_AGENT_BURST` | `5`, `20`, `5`, `20` | Rate limits, kept in the process (ADRs 0056 and 0063). See [Rate limits](#rate-limits). |
| `ALLOWANCE_TRUSTED_PROXIES` | none | CIDRs of reverse proxies whose `X-Forwarded-For` the gateway believes. |

Amounts are `int64` micros inside the gateway (1 USD is 1,000,000 micros), with no floats. JSON amounts are decimal strings with a currency. The integers in the balances route's `today` figures are micros too (ADR 0058).

## REST API

The REST contract is [`internal/api/openapi.yaml`](internal/api/openapi.yaml); `make gen` regenerates the server code from it.

| Route | What it does |
| --- | --- |
| `POST /v1/owners` | Sign up with an email and a password. Public, and limited per client address (`429 too_many_signups`) |
| `POST /v1/sessions` | Log in and get a token that works for 15 minutes. Public, and limited per client address and per email (`429 too_many_logins`) |
| `GET /v1/owners/me`, `PATCH /v1/owners/me` | Read the signed-in owner; set or clear the delivery address (a mixed-case address must carry a valid EIP-55 checksum; lowercase is accepted and stored checksummed) |
| `GET /v1/profile`, `PUT /v1/profile` | Read or replace the owner's checkout profile (`name`, `email`, `phone`, `line_one`, `line_two`, `city`, `region`, `postal_code`, `country`). The reply adds `complete` and the `missing` required fields; with none saved, every field is empty. A partial profile may be saved (ADR 0074) |
| `POST /v1/agents` | Create an agent with a name, rules (`per_purchase`, `daily`, `any_seller`, `blocked_categories`, `allowed_sellers`) and an optional expiry. The reply holds its wallet address and its `alw_` key, shown once |
| `GET /v1/agents`, `GET /v1/agents/{id}` | Read agents with their rules and status (the key prefix, never the key). `?include=balances` adds each agent's balances, read in batches under one 5-second bound (ADR 0058). `GET /v1/agents/{id}` sends an `ETag` over the allowed-seller list (ADR 0071) |
| `PATCH /v1/agents/{id}` | Merge rule changes, replace the allowed sellers, freeze or unfreeze. An optional `If-Match` with that `ETag` applies the change only while the seller list is unchanged; otherwise `412 precondition_failed` and nothing is written (ADR 0071) |
| `POST /v1/agents/{id}/key` | Rotate the key: the old one stops working at once, and the new one is shown once |
| `DELETE /v1/agents/{id}` | Close the agent: its key stops working, and its rows and wallet key stay |
| `POST /v1/agents/{id}/issuer`, `DELETE /v1/agents/{id}/issuer` | Connect the agent to the owner's issuer card with an `opening_allocation`, or disconnect it. The reply holds the card's last four digits and expiry, never the number |
| `POST /v1/agents/{id}/issuer/allocations`, `.../returns` | Move whole cents from the owner's main balance to the card, or back. The request's `Idempotency-Key` goes on to the issuer, so a repeat moves nothing |
| `POST /v1/agents/{id}/issuer/card` | Replace the card. The number stays sealed in the gateway |
| `GET /v1/agents/{id}/balances` | The wallet (`available`, `reserved`, USDC) and the card (`status`, `available`, `held`, USD, and `last4`), with `spent_today` and `today` (the day's split by source and the declined count, in micros, ADR 0058). A card that cannot be read in 5 seconds is `unavailable`; an unreadable wallet is `503 balance_unavailable` (ADRs 0048 and 0051) |
| `GET /v1/agents/{id}/purchases`, `GET /v1/purchases/{id}` | List an agent's purchases, newest first, or read one with its status, reason, the rule and numbers behind a decline, and the stored detail (never the signed payment) |
| `POST /v1/agents/{id}/wallet/withdrawals`, `GET /v1/agents/{id}/wallet/withdrawals` | Withdraw USDC from the agent's wallet to an address, through the relayer (ADR 0045), or list the withdrawals with their status. Owner only, and never an MCP tool |
| `POST /v1/agents/{id}/tasks`, `GET /v1/agents/{id}/tasks`, `GET /v1/agents/{id}/tasks/{task}` | Queue a task for the agent, or read its tasks. `409 task_open` while one is open Each task has `cost` and `max_cost` (what the AI model cost, USD) and `spent` (what its approved purchases paid, one `{amount, currency}` per currency, `[]` for none; ADR 0073) |
| `POST /v1/agents/{id}/tasks/{task}/stop` | Stop an open task. The agent's next tool call fails |
| `GET /v1/agents/{id}/activity`, `GET /v1/agents/{id}/activity/stream` | The activity log, newest first, and the same rows live as server-sent events |
| `PUT /v1/issuer-connections/drizzle`, `DELETE /v1/issuer-connections/drizzle` | Link a Drizzle API client (`client_id` and `client_secret`), or remove the link. The gateway checks the pair and the `sub-accounts` scope before it saves anything (ADR 0034) |
| `GET /v1/issuer-connections`, `GET /v1/issuer-connections/{issuer}` | Read the owner's issuer connections (`active` or `broken`). The secret is never returned |

Every route except sign-up and log-in needs `Authorization: Bearer <token>`. Every POST, PATCH and DELETE needs an `Idempotency-Key` header (1 to 255 visible ASCII characters), except log-in. Repeating a request with the same key and the same body returns the first reply, and the same key with a different body is `409 idempotency_conflict`. Errors look like `{"reason": "...", "message": "..."}`. One owner never sees another owner's agents, purchases, tasks or connections: those IDs answer `404 not_found`. Stored replies are kept for 24 hours (ADR 0026).

### Rate limits

Rate limits are in the gateway's process (ADR 0056). Sign-up is limited per client address. Each agent's calls on `/mcp` and `/runner/*` are limited by agent ID once its key is accepted, so an unknown key gets `401` first. A refusal is `429` with `Retry-After` in seconds. The client address is the connection's peer, unless the peer is in `ALLOWANCE_TRUSTED_PROXIES`; then it is the rightmost `X-Forwarded-For` address that is not itself trusted. The limiters assume one replica: a restart forgets them. Local Compose raises the limits, because every test shares one address.

## The agent tools (MCP)

Agents connect to `/mcp` over Streamable HTTP with their own key as the bearer token (`Authorization: Bearer alw_...`). It is not part of `/v1`, and it takes no owner token or `Idempotency-Key`. A missing, unknown, rotated or closed key is `401`, before any MCP message is read. A frozen or expired agent still connects and is declined later, with a reason. The server keeps no session, so a rotated key stops working on the next call (ADR 0019).

| Tool | Input | Returns |
| --- | --- | --- |
| `get_budget` | none | Both balances and the rules. `wallet`: the address, the available and reserved USDC. `card`: `{"connected": false}` until an issuer is linked; then `connected`, `status` (the link's status, `broken` when the owner's key pair was rejected, or `unavailable` when the issuer did not answer in 5 seconds), `available` and `held` in USD. `rules`: the cap, the daily limit, what was spent today, the allowed sellers, blocked categories, expiry and frozen. `profile`: `on_file` (the owner's checkout profile is complete) and `ships_to` (`"<city>, <region>"`, only when on file); never the address |
| `pay_x402` | `url`, `request_id`, optional `method` and `body` | `approved`, `declined` with a reason and a retry flag, `paid_no_delivery`, `expired`, `pending` or `free`. The seller's reply is in `seller_response`, cut at 32 KB. There is no amount, payee or address input. A `request_id` reused for a different url, method or body is a tool error (ADR 0067) |
| `pay_checkout` | `shop_url`, `checkout_session_id` | The same statuses, plus `refunded` on a replay of a session the shop refunded, with the shop's `order_id` and `payment_ref`. `profile_incomplete` (not retryable) while the owner's checkout profile lacks a required field. There is no amount, merchant, card, provider or address input |
| `list_purchases` | optional `limit` (1 to 50, default 20) | The agent's own purchases, newest first |
| `start_task` | `goal` (1 to 4000 characters) | The owner's queued task if there is one, else a new task with the goal. Calling again returns the same task. Not a step |
| `finish_task` | `summary` (at most 4000 characters) | The task, ended `done` |

Before the first call to a host, `pay_x402` reads the seller's `GET /v1/merchant` and keeps it for an hour (ADR 0032). The descriptor's category goes through the blocked-category rule. Its payee must match the 402 offer, unless the owner has a payee on file for that host. For a seller that offers NFT delivery, the gateway writes the POST body itself: the owner's delivery address, or the agent's wallet when none is set. A seller with no descriptor is paid on its host alone, and one whose descriptor cannot be read is refused (`seller_error`, retryable).

Seller text is data. The tool descriptions say so, and nothing the gateway writes in a message or reason contains it (ADR 0050).

To connect Claude Code, Claude Desktop or another outside client, with the key kept in an environment variable and not in a file, see [`docs/clients.md`](docs/clients.md).

## Tasks and the activity log

A task groups an agent's tool calls under one goal and one set of limits (ADRs 0040 and 0049). MCP keeps no session, so a task is found by the agent's key. An agent has at most one open task (`queued` or `running`), held to one by a unique index.

- **Opening one.** The owner queues a task, and a runner claims it, or the agent calls `start_task`. The agent may open its own only when it has no task, or its last one ended `done`.
- **The gate.** One SDK middleware sits in front of every tool call, so a call the SDK refuses also counts. Each call but `start_task` is one step, taken by one conditional update, so twenty calls at the limit cannot pass it. A spent task ends `limit_reached`. After `stopped`, `failed` or `limit_reached`, only `start_task` can run again, and only for a task the owner queued, so the model cannot undo a stop.
- **Limits.** Steps count tool calls. Time runs from the first call, and a sweep ends overdue tasks. Cost comes only from the runner's reports.
- **The activity log.** One row per tool call and one per change to a task. Every row passes one redaction function, which replaces keys, JWTs, bearer tokens, Luhn-valid card numbers and the values of fields such as `client_secret`, the address lines, postal code, phone and email with `[redacted]`. A trigger refuses `UPDATE`, `DELETE` and `TRUNCATE` on the table, also for its owner (ADR 0041).
- **The live stream.** `GET /v1/agents/{id}/activity/stream` is server-sent events, read by polling once a second, and it resumes with `Last-Event-ID`. Each poll re-reads the two seconds before the newest row it sent and skips rows already sent, so a row that commits after a newer one still arrives, once (ADR 0069).

The runner routes take the agent key as the bearer token and sit outside `/v1`, as `/mcp` does:

| Route | Body | Reply |
| --- | --- | --- |
| `POST /runner/tasks/claim` | `{}` | `200` with the agent's queued task, now `running`. `404 not_found` when nothing is queued |
| `POST /runner/tasks/{task}/steps` | `{"cost_micro": <0 to 10^12>, "note": "<at most 500 characters>"}` | `200` with the task. A report that reaches the cap answers `"status": "limit_reached"`, which is the runner's signal to stop |

## Runner, CLI and pages

- **Pages** (ADR 0020, ADR 0051, ADR 0052, ADR 0076). `/signup`, `/login`, `/agents`, `/wallets`, `/connections` and `/profile` work without JavaScript; htmx (vendored, no CDN) only makes navigation smoother. The session token is kept in an HTTP-only, `SameSite=Strict` cookie. The agents page creates agents, and the agent key and wallet address appear once. Each agent's page (`/agents/{id}`) shows the wallet and card balances, a Today strip with what is left of the daily limit and an "i" that explains it, the rules, the tasks, the purchases with the reason for each decline, and the live activity log. The owner can edit the rules, freeze, rotate the key, give a task, stop a task, connect the agent's Drizzle card with an opening amount, move money onto the card or back, and close the agent. The connections page shows the linked Drizzle account, the agents whose card runs through it and the total in the agents' USDC wallets, and every signed-in page shows the owner's email in the rail (ADR 0072). The Profile page edits the checkout profile and lists what is still missing, and each agent's page says where goods ship, or that goods purchases are declined until a profile is added (ADR 0074). The read-only Wallets page lists each agent's USDC wallet with its full address and its card balance, with the total the read wallets hold; it adds no figure the other pages do not show, and funding stays a transfer to the address (ADR 0076). The pages call the REST API in process, so they can do nothing the API refuses. The only script is a small static file for the live log, and it works under a strict content security policy.
- **`allowancectl`** (`go run ./cmd/allowancectl`) manages agents from a terminal, with `ALLOWANCE_OWNER_EMAIL`, `ALLOWANCE_OWNER_PASSWORD` and `ALLOWANCE_GATEWAY_URL` (default `http://127.0.0.1:8081`): `signup`, `agent create --name N --per-purchase 1.50 --daily 10.00 [--seller host] [--any-seller] [--expires-in 24h]`, `agent list`, `agent freeze|unfreeze <id>`, `agent allow-seller <id> <host>` (conditional on the list it read, re-read and retried once if another edit landed first), `agent withdraw <id> <to-address> <amount> [--key K]`, `agent withdrawals <id>`, and `fund <wallet> <amount>`, which mints mock USDC on the local chain and is for the demo only.
- **Scripted runner** (`go run ./cmd/runner --brain=script --scenario=scenarios/b4.yaml`, ADR 0025). A scenario file lists agents (rules, funds, frozen, expiry) and steps: MCP tool calls with the results they must produce, `fault` steps that pause a Compose service, and `wait` steps. The runner creates and funds the agents, calls the tools with each agent's own key, and fails at the first step whose result differs.
- **LLM runner** (`ALLOWANCE_ENV=local ALLOWANCE_AGENT_KEY=alw_... ALLOWANCE_MODEL_API_KEY=... go run ./cmd/runner --brain=llm`, ADR 0042). It claims the agent's queued task, opens the gateway's `/mcp` and any `--seller-mcp name=url` servers, and lets a model pick the tool calls. Text from a seller is marked as data. The model never supplies a payee, amount or address. Each turn's cost is reported to the gateway, and the runner stops before a turn whose worst case could pass the task's cost cap. The first provider is Anthropic's Messages API (`claude-sonnet-5-5`, set with `--model` or `ALLOWANCE_MODEL_NAME`). The runner refuses when `ALLOWANCE_HOSTED` is set, when `CI` is set and when `ALLOWANCE_ENV` is not `local`. Tests use a scripted fake model, never a key.
- **Scenario files** ([`scenarios/`](scenarios)). [`b4.yaml`](scenarios/b4.yaml) (a $5 wallet, a $1.50 seller), [`b5.yaml`](scenarios/b5.yaml) (the rules), [`b6.yaml`](scenarios/b6.yaml) (one request ID pays once), [`b7.yaml`](scenarios/b7.yaml) (a hostile seller), [`b8.yaml`](scenarios/b8.yaml) (one task, three brains, the same purchases), [`b9.yaml`](scenarios/b9.yaml) (a seller down, the chain down, a payment that expires), [`b10`](scenarios/b10.yaml) to [`b21`](scenarios/b21.yaml) (the card scenarios, with `issuer`, `owner`, `check` and `session` steps), [`nft.yaml`](scenarios/nft.yaml) (two NFTs from Shop3), and [`demo.yaml`](scenarios/demo.yaml) and [`demo-hosted.yaml`](scenarios/demo-hosted.yaml) (the demo agents; the hosted one has no `fund:` line and waits for the faucet grant).
- **Hostile seller and the secret scan** (ADR 0050). The sample seller also serves paths that attack the buyer: `/hostile/payee/{id}` names another payee, `/hostile/note/{id}` adds an instruction to pay more, and `/hostile/upsell/{id}` answers 402 for ten times the price. [`b7.yaml`](scenarios/b7.yaml) runs all three. `internal/secretscan` looks for exact known secrets and for `alw_` keys, JWTs and Luhn-valid card numbers; a finding gives the source and the kind, never the value.

### Run an agent from your own Claude

Any agent can be run by the Claude Code on your machine, so the gateway needs no model key (ADR 0075). The agent's page has a "Run this agent" panel with the commands below filled in for this gateway:

1. Create the agent and keep its key: it is shown once, at creation, and Rotate key makes a new one and stops the old. The panel never shows it.
2. Give the agent a task, choosing "An outside client", or skip this and let Claude pick its own goal.
3. In your shell run `claude mcp add --transport http allowance <gateway>/mcp --header "Authorization: Bearer <your agent key>"`, with the gateway's address from the panel (`ALLOWANCE_PUBLIC_URL`, else `http://127.0.0.1:8081`). To let Claude browse the shop, add its MCP server too: `claude mcp add --transport http shop3 <shop>/mcp` (the panel shows this line when `ALLOWANCE_SHOP_URL` is set).
4. Start Claude Code and paste the prompt the panel shows while a task is queued: "Call start_task, do the task it returns using the shop tools and pay_checkout, then call finish_task with a summary."

The gateway checks the agent's key and rules on every call, as for any outside client, and a task you drive from your own Claude reports no model cost. claude.ai connectors and Claude Desktop need MCP sign-in (OAuth), which is deferred. The [client guide](docs/clients.md) has the other setups.

## The issuer interface

`internal/issuer` is the one interface the gateway uses to talk to a card issuer (ADR 0028): `Verify`, `Account`, `Onboard`, `Balance`, `Allocate`, `Return`, `SyncRules`, `Freeze`, `ReplaceCard` and `Offboard`. Amounts are micros; the adapter rounds rules to whole cents at the issuer's boundary.

- `internal/issuer/drizzle` is the Drizzle adapter (ADRs 0037 and 0047). Each agent is a sub-account at Drizzle, whose `reference` is the gateway's agent ID, and the API client needs the `sub-accounts` scope. It caches a client-credentials token and drops it on any `401`. Its errors are fixed sentences, never a reply body.
- `internal/issuer/fake` is an in-memory issuer in Drizzle's shape, with test hooks. `cmd/fakeissuer` runs it as a container for the end-to-end tests. `internal/issuer/issuertest` is the suite every implementation must pass.
- `internal/links` connects an agent to its owner's issuer card (ADR 0035). The gateway commits a freeze, a rule change, a close or a disconnect first, and the issuer is told after the commit. A 30-second loop retries anything that did not land, and a card payment waits until the issuer is in step. Connecting commits a `pending` link before the issuer is called, and nothing reads a pending link as a link; a job every minute finishes pending links older than 30 seconds with the same body, and after 10 failed attempts logs the agent ID and leaves the owner's repeat to finish it (ADR 0070).
- `internal/connections` runs the background check, which marks a connection `broken` on a `401` or a missing scope and leaves it alone on an outage (ADR 0034).

## Kubernetes (hosted)

`deploy/k8s/allowance` is the Kustomize base the hosted demo runs from (ADR 0059): a namespace `allowance`, its own Postgres, one gateway replica, a ConfigMap and an Ingress on a placeholder host, `allowance.localhost`, which the hosted deploy replaces. The Secret `allowance-secrets` is not in the base; [`secrets.example.env`](deploy/k8s/allowance/secrets.example.env) lists its keys.

- `make images` builds the gateway image `allowance-gateway:$IMAGE_TAG` for this machine's platform, and `make images-arm64-check` builds it for arm64 and checks that it starts.
- `make hosted-secrets` writes the values once to the git-ignored `deploy/k8s/allowance/.env.hosted` and applies them, only to a `k3d-*` context (ADR 0061).
- `make k3d-check` builds, imports and applies all of it on a local k3d cluster named `allowance`, and waits for `/readyz`. `make k3d-down` removes the cluster. k3d and kubectl must be on PATH.
- The nightly reset is the CronJob `allowance-reset`, at 03:00 UTC, running `resetdemo` from the same image (ADR 0060). It sweeps each agent wallet's USDC to the faucet pool, waits for the transfers to confirm, then drops and recreates the schema and runs the migrations. It never deletes a row, so the activity log's insert-only trigger comes back with its table. It refuses unless `ALLOWANCE_RESET_CONFIRM` names the database, and while the gateway answers `/readyz`. Nothing in the cluster scales the gateway down yet, so `reset-cronjob.yaml` lists the steps an operator runs by hand.

## Part of a three-repo project

| Repo | Role |
| --- | --- |
| `allowance` (this repo) | The spending gateway: agent wallets, owner rules, the MCP tools and the pages |
| [`drizzle-and-pour`](https://github.com/Dentsun/drizzle-and-pour) | The card issuer processor: real-time card authorization (Drizzle), clearing, USDC settlement and treasury (Pour). Allowance's first issuer: it provides agent sub-accounts, cards and API clients |
| [`shop3`](https://github.com/Dentsun/shop3) | A storefront for AI agents: goods in USD by card through checkout sessions, and NFTs in USDC over x402 |

Each repo runs alone. Allowance calls Drizzle's agent and API-client contract, and pays at Shop3. Nothing here needs the other two to run, and connecting them is configuration.

## Repository rules

See [AGENTS.md](AGENTS.md) for the rules every change follows, and [docs/adr/](docs/adr/) for the recorded decisions. [`DECISIONS_AND_ARCHITECTURE.md`](DECISIONS_AND_ARCHITECTURE.md) describes the system as built, with the decision log and the glossary in [GLOSSARY.md](GLOSSARY.md).

## Licence

Apache-2.0. See [LICENSE](LICENSE).
