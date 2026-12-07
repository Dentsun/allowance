# Allowance

A spending gateway for AI agents. An owner creates an agent, the agent gets its own USDC wallet, and the owner can connect a card issuer to give it a card as well. The agent pays through the gateway's MCP tools. The gateway enforces the owner's rules and keeps every key and card number away from the model.

> Status: early. The design is written, the gateway migrates its own database, owners can sign up, log in and read or change their profile over a REST API, owners can create, change, freeze, rotate the key of and close agents (each with its own wallet key, stored encrypted), the rules and the check-and-reserve step that decides whether an agent may spend (the pay flow uses it), a wallet that reads its token balance and signs x402 payments, the pay flow (a payment is made at most once per request ID and a 30-second reconciler settles stuck ones), the purchase read routes, an MCP endpoint for agents (`get_budget`, `pay_x402`, `pay_checkout`, `list_purchases`), a sample x402 seller, a mock USDC token on the local chain, plain sign-up, log-in and agents pages, an owner CLI (`allowancectl`), a scripted runner with scenario files for B4, B5, B6 and B9, and the seller descriptor (a seller's payee, category and NFT delivery address are read from its `/v1/merchant`) with an NFT purchase from the wallet against Shop3, and the card checkout against a Shop3 checkout session, with a Drizzle and Pour adapter that the card scenarios run against a fake issuer in `make test-e2e-shop3` and against the real Drizzle and Pour stack in `make smoke`. Testnet only, no real cards or money.

## What it will do

- **Wallet payments:** every agent has a wallet. It pays x402 sellers in USDC by signing a one-time authorization. The wallet never needs gas.
- **Card payments (optional):** connecting an issuer adds a sub-account and a card to an agent. The agent pays card checkouts by handing the gateway a checkout session ID; the gateway swaps the card for a one-time, bounded payment token and never shows the card to the model.
- **Owner rules, checked outside the model:** allowed sellers, a per-purchase cap, a daily limit across both funding sources, an expiry, freeze and key rotation.
- **Any MCP client:** the same tools work with Claude Desktop, Claude Code, a scripted runner for tests, or an LLM runner for demos.

## Run it locally

You need Go 1.25.4, Docker, `make` and `bash`.

```bash
make tools   # once: sqlc, goose, oapi-codegen, templ and golangci-lint into ./bin
make up      # Postgres, Anvil (with the mock USDC deployed), the gateway and the sample seller, all waited on
make demo    # make up, then scenario B4: an agent pays the seller three times and is declined on the fourth
make down    # stop everything and delete the database volume
```

`make demo` needs only Go and Docker: the generated page code is committed, so `make tools` and `make gen` are not needed first. It leaves the stack up, so you can open the pages below; `make down` stops it.

| Service | URL or address (127.0.0.1 only) |
| --- | --- |
| Gateway | `http://127.0.0.1:8081` (`/healthz`, `/readyz`; the pages at `/signup`, `/login` and `/agents`); run outside Compose it binds `127.0.0.1` unless `ALLOWANCE_HTTP_HOST` says otherwise |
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
- `make test-e2e-shop3` (the scenarios that need Shop3, added from `../shop3`, and the fake issuer, see below; run `make down COMPOSE_EXTRA="deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml"` afterwards)

Before a release, by hand (ADRs 0006, 0007 and 0038): `make smoke` runs the issuer suite and the card scenarios against the real stacks. These are Drizzle and Pour's services (from `DRIZZLE_DIR`, default `../drizzle-and-pour`, as its own Compose project), Shop3 on Drizzle's network-sim acquirer (from `SHOP3_DIR`, default `../shop3`), this gateway, one Anvil and `MockUSDC`. From a git worktree, set both as absolute paths, for example `SHOP3_DIR=/path/to/shop3 make smoke DRIZZLE_DIR=/path/to/drizzle-and-pour`. It builds `drizzlectl` into `bin/` and joins the two projects by the Docker network `allowance-smoke`. The stacks stay up afterwards; `make smoke-down`, with the same two paths, removes both and the network. Do not run it beside another Drizzle and Pour stack: they share a project name and host ports. It refuses to start while a Drizzle and Pour database volume exists, since one left by another checkout keeps that checkout's migrations; stop that stack first. Memory, from the `mem_limit` values: about 7.9 GiB for the long-running containers (Drizzle and Pour 6 GiB: Postgres and Kafka 1.5 GiB each, Kafka Connect and Temporal 1 GiB each, Temporal UI 256 MiB and six services at 128 MiB, one more with Pour; this stack 1.1 GiB; Shop3 768 MiB), under the 12 GB budget. At start, the two contract deploy jobs add 1 GiB for a short while, and Drizzle and Pour's migration, connector and Temporal setup jobs, which have no limit, run briefly too. Measured by `docker stats` on the first full run, with every container idle after the scenarios: about 1.5 GiB in use (Kafka Connect 0.5 GiB, Kafka 0.4 GiB, Drizzle and Pour's Postgres 0.2 GiB, the rest under 0.15 GiB each).

[`env.example`](env.example) lists the variables that override the ports, the gateway's bind address, the database URL and the chain, and the secrets and token address the gateway requires.

### Testnet by hand

`make smoke-testnet` runs the gateway on Base Sepolia (chain 84532) with Circle's testnet USDC, and an agent buys one NFT from Shop3's Base Sepolia deployment (ADR 0011). It is never run in CI or by `make test-e2e`.

1. Export, from a git-ignored file, the variables in the testnet block of [`env.example`](env.example): `ALLOWANCE_CHAIN_RPC_URL`, `ALLOWANCE_CHAIN_ID=84532`, `ALLOWANCE_TOKEN_ADDRESS` and, for withdrawals, `ALLOWANCE_RELAYER_KEY` (a fresh key funded with testnet ETH). The override puts the relayer key in the gateway container's environment, where `docker inspect` can read it: acceptable for a throwaway testnet key on your own machine, nowhere else.
2. `make up COMPOSE_EXTRA=deploy/compose/compose.testnet.yml`, then `allowancectl signup` and `agent create`, and send the agent's wallet testnet USDC from the faucet. Set the delivery address with `PATCH /v1/owners/me` (`allowancectl` has no command for it).
3. Export `ALLOWANCE_TESTNET_SHOP_URL`, `ALLOWANCE_TESTNET_NFT` and `ALLOWANCE_TESTNET_AGENT_KEY`, then `make smoke-testnet`. It pays twice under one fresh request ID and expects one payment; check the NFT and the balances on the explorer.
4. Withdraw with `allowancectl agent withdraw <id> <address> 1.00 --key k1`, twice with the same key, and check one transfer on the explorer.

**`make down` deletes the database volume, and the sealed wallet keys with it:** withdraw the agent's testnet USDC first. Use `make down COMPOSE_EXTRA=deploy/compose/compose.testnet.yml`.

## The gateway

At start the gateway applies its database migrations and exits if it cannot reach or migrate the database. `ALLOWANCE_JWT_KEY` and `ALLOWANCE_MASTER_KEY` are required (at least 32 bytes each, no default in code; `make up` uses local-only values). `ALLOWANCE_TOKEN_ADDRESS` (the one token it pays in) is required too, and `ALLOWANCE_CHAIN_RPC_URL` and `ALLOWANCE_CHAIN_ID` default to the local Anvil; the RPC URL may hold a provider key and is never logged. `ALLOWANCE_ENV` is `local` or `production` (the default). `ALLOWANCE_SELLER_HTTP_HOSTS` (default empty) lists the seller host names that may be called over plain `http`; every other seller needs `https`, there is no implicit localhost, and the gateway refuses to start with the list set unless `ALLOWANCE_ENV` is `local` (`make up` sets both, the list to the sample seller, `seller`; ADR 0032). `ALLOWANCE_ISSUER_DRIZZLE_URL` (default none) is the base URL of Drizzle's accounts API: an `https` URL, or `http` when `ALLOWANCE_ENV` is `local`. Without it the `drizzle` issuer is not offered: linking answers 404 and no check runs, and a connection saved earlier stays readable and removable. `ALLOWANCE_ISSUER_CHECK_SECONDS` (default 300) is how often every active issuer connection is checked with a fresh token (ADR 0008, ADR 0034). `ALLOWANCE_PAYMENT_PROVIDERS` (default none) is the only place a card may be sent: a comma list of `name=url`, where the name is the payment provider a shop's checkout session names (Shop3 says `mock` or `network-sim`) and the URL is checked like the issuer URL. Unset, no card goes anywhere; the Shop3 override sets `mock` to Shop3's mock provider (ADR 0036). `ALLOWANCE_RELAYER_KEY` (default none, 64 hex characters, never logged) is the key that pays the gas of withdrawals; unset, Anvil's unlocked account sends them on chain 31337 and withdrawals are off on any other chain (ADR 0045). The master key seals wallet private keys, issuer client secrets and stored request replies; lose it and the wallet keys and issuer secrets are unreadable. The REST contract is [`internal/api/openapi.yaml`](internal/api/openapi.yaml); `make gen` regenerates the server code from it.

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
| `DELETE /v1/agents/{id}` | Close the agent: its key stops working, its rows and wallet key stay. A card link goes to `closing` and the issuer is asked to close its agent after the close is committed |
| `POST /v1/agents/{id}/issuer` | Connect the agent to the owner's issuer card with an `opening_allocation` in whole cents (`"0.00"` for none). The reply holds the card's last four digits and expiry (never the number), `opening_allocation` (`allocated`, `refused` when the main balance cannot cover it, or `none`) and `synced`. An agent is connected once: `409 already_connected`; no active connection is `409 no_connection`. A lost issuer reply is repaired by repeating the request |
| `DELETE /v1/agents/{id}/issuer` | Disconnect: the link is `closing` until the issuer reports the agent closed, and the money goes back to the owner's main balance there. The agent keeps its wallet |
| `POST /v1/agents/{id}/issuer/allocations`, `.../returns` | Move `amount` (whole cents) from the owner's main balance to the card, or back. The request's `Idempotency-Key` goes to the issuer, so a repeat moves nothing; `422 insufficient_funds` when the money is not there |
| `POST /v1/agents/{id}/issuer/card` | Replace the card: the number stays sealed in the gateway, the reply shows the new last four digits |
| `GET /v1/agents/{id}/purchases` | List an agent's purchases, newest first (`limit` 1 to 100, default 50) |
| `POST /v1/agents/{id}/wallet/withdrawals` | Withdraw `amount` USDC from the agent's wallet to `to_address` (ADR 0045). Under the agent's lock the amount must fit the balance less open wallet reservations and pending withdrawals, else `422 insufficient_wallet_funds`. The agent's wallet signs an EIP-3009 transfer and a relayer sends it and pays the gas. The reply is `202` with status `pending`, a repeat included. Not counted against the daily limit; a frozen or closed agent may withdraw. `503 withdrawals_off` with no relayer, `503 chain_unavailable` when the balance cannot be read. Never an MCP tool |
| `GET /v1/agents/{id}/wallet/withdrawals` | List an agent's withdrawals, newest first (at most 50), with their status: `pending`, `submitted`, `confirmed` or `failed`. The reconciler settles each by the token's `authorizationState`; one never sent fails after its 5-minute window and its amount is free again |
| `GET /v1/issuer-connections`, `GET /v1/issuer-connections/{issuer}` | Read the owner's issuer connections (`active`, `broken`; `removed` ones are hidden): issuer, account at the issuer, client ID, when it was last checked. The secret is never returned |
| `PUT /v1/issuer-connections/drizzle` | Link a Drizzle account with `client_id` and `client_secret`. The gateway gets a fresh token, requires the `agents` scope, reads `/v1/me` and saves only if the customer has exactly one account; a wrong pair is `422 connection_rejected`, a missing scope `422 missing_scope`, an issuer outage `502 issuer_unavailable`, and nothing is saved. Linking again replaces the pair and restores a broken connection |
| `DELETE /v1/issuer-connections/drizzle` | Remove the connection and drop its sealed secret. `409 connection_in_use` while an agent is still connected through it |
| `GET /v1/purchases/{id}` | Read one purchase with its status, reason, the rule and numbers that declined it, and the stored detail (never the signed payment) |

Every route except sign-up and login needs `Authorization: Bearer <token>`. Every POST, PATCH and DELETE needs an `Idempotency-Key` header (1 to 255 visible ASCII characters, 0x21 to 0x7E, no spaces), except login. Sign-up keys share one namespace, so send a random key such as a UUID. Repeating a request with the same key and the same body returns the first reply, and the same key with a different body is `409 idempotency_conflict`. Errors look like `{"reason": "...", "message": "..."}`. One owner never sees another owner's agents, purchases or issuer connections: those IDs answer `404 not_found`.

## The agent tools (MCP)

Agents connect to `/mcp` over Streamable HTTP with their own key as the bearer token (`Authorization: Bearer alw_...`). It is not part of `/v1`: no owner token, no `Idempotency-Key`. A missing, unknown, rotated-away or closed-agent key is `401` with a `WWW-Authenticate: Bearer` challenge before any MCP message is read; a frozen or expired agent still connects and is declined later with a reason. The server keeps no session, so a rotated key stops working on the next call.

| Tool | Input | Returns |
| --- | --- | --- |
| `get_budget` | none | The wallet address, its available and reserved USDC (reserved counts open wallet payments and pending withdrawals), the rules (per-purchase cap, daily limit, spent today, whether any seller is allowed (`any_seller`) or which hosts are (`allowed_sellers`), blocked categories, expiry, frozen) and `card` (`{"connected": false}` until an issuer is linked) |
| `pay_x402` | `url`, `request_id`, optional `method` and `body` | `approved`, `declined` with a reason and a retry flag, `paid_no_delivery`, `expired`, `pending` or `free`; the seller's reply is in `seller_response`, cut at 32 KB. There is no amount, payee or address input |
| `pay_checkout` | `shop_url`, `checkout_session_id` | The same statuses as `pay_x402` but `free` and `paid_no_delivery`, with the shop's `order_id` and the card network's lifecycle ID as `payment_ref` when approved. There is no amount, merchant, card or provider input |
| `list_purchases` | optional `limit` (1 to 50, default 20) | The agent's own purchases, newest first |

Before the first call to a host, `pay_x402` reads the seller's descriptor (`GET /v1/merchant`) and keeps it for an hour (ADR 0032). Its category goes through the agent's blocked-category rule, its `pay_to` must be the payee in the 402 offer (unless the owner has a payee on file for the host), and for a seller that offers NFT delivery the gateway writes the POST body itself: the owner's delivery address, or the agent's wallet when none is set. A seller with no descriptor is paid on its host alone; one whose descriptor cannot be read is refused (`seller_error`, retryable).

`pay_checkout` pays a shop's ACP 2026-04-17 checkout session with the card the owner's issuer gave the agent (ADR 0036). It reads the descriptor, refuses an agent with no card link or a broken connection (`no_funding_source`, nothing recorded), reads the session (ready for payment, in `usd`, with a total and a payment handler), looks up the session's provider in `ALLOWANCE_PAYMENT_PROVIDERS` (an unknown one is refused before any card is read), and reserves the total in USD micros against the same rules and daily counter as the wallet. It then swaps the card for a one-time token at the provider, bound to this merchant, this session, at most the total, `USD` and 4 minutes 30 seconds and keyed by the purchase ID, stores the token sealed, and completes the session with the same key. A decline maps the card response code to a reason (a missing code, or one that is not two digits, is `unknown`); a token the shop rejects (its total rose after the read) is `payment_mismatch`. An unclear answer from complete is retried once with the same key and never released: the purchase stays `pending` and the reconciler replays complete after the token has expired, so it can only find a payment that already happened. The session plays the part of the request ID: the same session returns the same result, and after a retryable decline the next call makes a new attempt. A purchase whose shop merchant differs from its descriptor is `payment_mismatch`.

Seller text is data: the `pay_x402` and `pay_checkout` descriptions say so, and nothing the gateway writes (`message`, `reason`) contains it. Failures are tool errors with fixed sentences. The choice of SDK and the auth design are in [ADR 0019](docs/adr/0019-mcp-server.md).

## The pages, the CLI and the scripted runner

- **Pages** (ADR 0020). `/signup`, `/login`, `/agents` and `/connections` work without JavaScript; `htmx` (vendored, no CDN) only makes navigation smoother. After log-in the 15-minute session token is kept in an HTTP-only, `SameSite=Strict` cookie that is renewed while you keep using the pages, for at most 12 hours after you log in. The agents page lists your agents (name, status, wallet address, key prefix, rules) and creates one: the agent key and wallet address appear **once**, in the reply to the create, and a form submitted twice creates one agent. The pages call the REST API in process, so they can do nothing the API refuses. The connections page links a Drizzle API client (client ID and a password-type secret field that is never filled back in), shows each connection's status and last check, and disconnects it. Balances, freeze, key rotation and activity come with the agent detail page in a later task.
- **`allowancectl`** (`go run ./cmd/allowancectl`) manages agents from a terminal with `ALLOWANCE_OWNER_EMAIL` and `ALLOWANCE_OWNER_PASSWORD` (and `ALLOWANCE_GATEWAY_URL`, default `http://127.0.0.1:8081`): `signup`, `agent create --name N --per-purchase 1.50 --daily 10.00 --seller seller`, `agent list`, `agent freeze|unfreeze <id>`, `agent allow-seller <id> <host>`, `agent withdraw <id> <to-address> <amount> [--key K]` (without `--key` it prints a fresh key first: repeat with it to retry safely), `agent withdrawals <id>`, and `fund <wallet> <amount>` (mints mock USDC on the local chain, demo only).
- **Scripted runner** (`go run ./cmd/runner --brain=script --scenario=scenarios/b4.yaml`, ADR 0025). A scenario file lists agents (rules, funds, frozen, expiry) and steps: MCP tool calls with the results they must produce, `fault` steps that pause a Compose service, and `wait` steps. The runner creates and funds the agents, calls the tools with each agent's own key, and fails at the first step whose result differs. The end-to-end suite runs the same files: [`scenarios/b4.yaml`](scenarios/b4.yaml) (the $5 wallet and the $1.50 seller), [`b5.yaml`](scenarios/b5.yaml) (the rules), [`b6.yaml`](scenarios/b6.yaml) (one request ID pays once) and [`b9.yaml`](scenarios/b9.yaml) (a seller down, the chain down, a payment that expires; it needs the docker CLI and takes about 30 seconds). The sample seller's `/hold/{id}` path takes a signed payment and never settles it, for the last case. [`nft.yaml`](scenarios/nft.yaml) needs Shop3: `make up COMPOSE_EXTRA=deploy/compose/compose.shop3.yml` adds it from `../shop3` (set `SHOP3_DIR` if the folder is elsewhere, and always from a git worktree, where `../shop3` does not exist) on the same Anvil and token, and then `go run ./cmd/runner --brain=script --scenario=scenarios/nft.yaml` buys two stamp NFTs from the agents' wallets. `make test-e2e-shop3` runs the same file and checks the NFTs arrive at the owner's delivery address. The card scenarios ([`b10`](scenarios/b10.yaml), [`b11`](scenarios/b11.yaml), [`b12`](scenarios/b12.yaml), [`b13`](scenarios/b13.yaml), [`b17`](scenarios/b17.yaml), [`b20`](scenarios/b20.yaml) and [`b21`](scenarios/b21.yaml)) add an `issuer` setup (the owner's account at the issuer, funded and linked before the agents are made), `owner` steps (connect an agent with an allocation, disconnect it, link a new key pair), `issuer` steps done at the issuer out of the gateway's sight (an issuer-side rule, revoking the pair), `check` steps that poll what the gateway does not show (the issuer's balances, the link and connection status, the issuer's trial balance) and a `session` name that opens a Shop3 checkout session for `pay_checkout`. `make test-e2e-shop3` runs them against the `fake-issuer` container through the gateway's real Drizzle adapter; a check marked `mode: smoke` (holds, the trial balance) is logged as smoke only there and runs in `make smoke` (ADR 0007).
- Stored idempotency replies, which can hold an agent key, are kept for 24 hours and then swept (ADR 0026); a key reused after that is a new request.

## The issuer interface

`internal/issuer` is the one interface the gateway uses to talk to a card issuer (ADR 0028): `Verify`, `Account`, `Onboard`, `Balance`, `Allocate`, `Return`, `SyncRules`, `Freeze`, `ReplaceCard` and `Offboard`. Amounts are micros; `ExactCents` refuses a sub-cent amount and the `Rules` helpers floor the per-purchase cap and the daily limit to whole cents, at least 1. An adapter returns the package's sentinel errors and `reasons.FromIssuer` maps them: a broken connection or a missing scope is `no_funding_source`, an outage is `processor_unavailable`, an allocation above funds is `insufficient_funds`. `internal/issuer/fake` is an in-memory issuer that hands each agent one of Shop3's seeded test cards (`SetOutcome` switches the card, `Revoke` kills a key pair), and `internal/issuer/issuertest.Run` is the suite every implementation must pass. `internal/issuer/drizzle` is the Drizzle adapter (ADR 0037): the whole interface over Drizzle's accounts API, with the client-credentials token cached until a minute before it expires (`Verify` always takes a fresh one, and any 401 drops the cached one). Its errors are the package's sentinels with a fixed sentence (method, path, status), never a reply body; `SyncRules` never sends Drizzle's merchant or MCC lists, so a rule the owner set there stays; `ReplaceCard` sends a fresh key each time. `fake.Handler` serves the fake in Drizzle's shape, with test hooks under `/fake/v1/`; `cmd/fakeissuer` runs it as a container for the end-to-end tests, and `TestDrizzle_PassesSuiteAgainstTheFake` runs the adapter through the whole suite against it in every `make test`. `internal/connections` opens a connection's sealed secret and runs the background check, which marks a connection `broken` on a 401 or a missing scope and leaves it alone on an outage (ADR 0034). `internal/links` connects an agent to its owner's issuer (ADR 0035). Onboarding inserts the link row, sends the issuer a body that cannot change between attempts (agent ID, name, expiry, the opening allocation and 1-cent limits), seals the card number under its own keystore purpose, and then sends the real rules; if the reply was lost the repeat meets the same issuer agent and asks `ReplaceCard`. A link is *in step* when the issuer holds the agent's rules version and its freeze state. Freezing, a rule change, closing and disconnecting are committed in the gateway first and the issuer is told after the commit; a failure leaves the link out of step and a loop (every 30 seconds) retries, and until then a card payment waits for the issuer (`budget.ErrCardUnsynced`, which `pay_checkout` answers as `processor_unavailable`; wallet payments are unaffected). The link stays `closing` until `Balance` reports the agent `closed`. With `ALLOWANCE_ISSUER_DRIZZLE_URL` set the gateway offers the Drizzle issuer for linking, the connection check and the agent routes; without it those routes answer 404 and `pay_checkout` answers `no_funding_source`.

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
