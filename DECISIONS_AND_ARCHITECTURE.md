# Allowance: decisions and architecture

> **KEEP THIS FILE IN SYNC.** Update it in the same change as the thing it describes:
> - a new or changed ADR: add or edit its row in the decision log (section 4);
> - code that changes a component, flow or boundary: edit section 3;
> - a decision settled, or a new open question: move it between sections 4 and 5;
> - every edit: add a line to the changelog (section 8).
>
> If a decision here and an ADR disagree, the ADR wins and this file is wrong: fix it. Never change a recorded decision silently: supersede it with a new ADR and mark the old row "Superseded".
> Agents: do not end a task that touches a decision, a boundary or a flow without updating this file. It is how the owner keeps understanding what the agents built.

Last updated: 2026-12-06. State of the repo when written: the scripted runner, the owner CLI and the sign-up, log-in and agents pages (see the State paragraph), governance files, the build foundation, a gateway that migrates its own database and serves health checks, the owner sign-up, login and profile routes and the agent routes (create with a sealed wallet key, rules, rotate, close), a software keystore, the rules and check-and-reserve service, the wallet (token balance with a 5-second cache and EIP-3009 signing) and an x402 header client, the pay flow that uses them (`purchases.Service.Pay`, the purchase read routes and a 30-second reconciler), the MCP endpoint (`get_budget`, `pay_x402`, `list_purchases`), a sample x402 seller, and a mock USDC token on the local chain.

## 1. The ecosystem

Three portfolio systems are meant to work together as one app ecosystem:

| System | Role | Repo |
| --- | --- | --- |
| **Drizzle and Pour** | Issuer processor: real-time card authorization (Drizzle), clearing, USDC settlement and treasury (Pour) | `drizzle-and-pour` |
| **Allowance** (this repo) | Spending gateway for AI agents: gives each agent a wallet and rules, pays sellers on the agent's behalf | `allowance` |
| **shop3** | A storefront for AI agents, exposed as an MCP; sells goods by card and NFTs in USDC | `shop3` |

```text
 agent / owner client
        | MCP (alw_ key)
        v
 +-------------+  x402 (USDC) / checkout session   +---------------+
 |  Allowance  | --------------------------------> |     shop3     |
 |  gateway    |                                   |  (MCP + REST) |
 +-------------+                                   +---------------+
        | issuer API (agents, API client token)            | acquirer API (cards)
        v                                                  v
 +------------------------------------------------------------------+
 |  Drizzle and Pour: card authorization, ledger, clearing, USDC    |
 |  treasury and settlement (network-sim plays network and acquirer)|
 +------------------------------------------------------------------+
```

Who calls whom: Allowance calls shop3 and Drizzle. shop3 calls Drizzle's acquirer API only. Drizzle never calls Allowance, and shop3 never calls Allowance. A payer looks up the payment provider itself (it is never taken from a seller-supplied URL).

The bar for the whole ecosystem: not a production app (testnet, no clients), so security is not hardened and small edge cases can wait; it must show solid system design, scalable-systems thinking, and work with the stated properties (idempotency, atomic checks, invariants). AI agents write most of the code, so choose by outcome, not effort.

## 2. Allowance in one page

**Purpose.** An owner creates an agent and sets rules (per-purchase cap, daily limit, allowed merchants, blocked categories, expiry). Every agent gets its own USDC wallet. An optional issuer connection (Drizzle first) adds a card. The agent is an MCP client holding an `alw_` key; it can only spend through the gateway, and the gateway enforces the rules.

**Actors.** Owner (signs up, creates agents, sets rules, gives tasks, freezes an agent). Agent (MCP client). Operator (asks why a payment was declined). Merchant (shop3 or any x402 seller).

**Components.** `gateway` (the service), `runner` (the agent brain: an LLM or a script), `allowancectl` (CLI), and a sample x402 seller. One Go module.

**Stack.** Go 1.25.4, PostgreSQL (`pgx` v5, `sqlc`, `goose`), the official MCP Go SDK over Streamable HTTP, Chi with `oapi-codegen`, `go-ethereum` with Foundry/Anvil and a `MockUSDC` token that implements EIP-3009, `templ` with htmx, OpenTelemetry, Prometheus, `slog`. Tests: testcontainers and `rapid`. Money is `int64` micros, never floats; decimal strings in JSON; UUIDv7 IDs.

**MCP tools.** `get_budget`, `pay_x402`, `pay_checkout`, `list_purchases`, `finish_task`.

**Main flows.**
- `pay_x402`: the agent asks to buy an NFT; the seller answers HTTP 402 with the price; the gateway checks the rules, reserves the amount, signs a USDC authorization (EIP-3009) from the agent's wallet and retries. The authorization nonce is derived from the purchase ID, so a retry cannot pay twice.
- `pay_checkout`: the gateway reads the shop's checkout session, swaps the card for a one-time token (bound to one session, one merchant, a maximum amount and a short time) at an allow-listed payment provider, then completes the session. The shop never sees a card number.
- Both flows run check-and-reserve in one Postgres transaction (a row lock plus a conditional update on the day's usage), so two simultaneous purchases cannot both pass the limit. A 30-second reconciler settles purchases that got stuck.
- Issuer linking: the owner pastes a Drizzle API client ID and secret; the gateway exchanges them for a 15-minute token, verifies them, and refreshes a minute early. A 401 marks the connection broken.

**Issuer rule sync.** Per-purchase cap, daily limit, allowed merchants, blocked categories and expiry are pushed to Drizzle (rounded down to cents). Card payments are refused until the rule version is synced. Drizzle uses cents; Allowance uses micros.

**State.** Built: governance (README, rules, licence, ADRs 0001 to 0020 and 0021 to 0026, `docs/acceptance.md`), and the build foundation. The Makefile (`tools`, `gen`, `check-gen`, `lint`, `test`, `test-contracts`, `test-int`, `test-e2e`, `up`, `down`; `test-int` runs `test-contracts` first), a Compose stack of Postgres, Anvil, the gateway and the sample seller, where a one-shot `token-deploy` service also deploys the `MockUSDC` token (`contracts/`) to Anvil at `0x5FbDB2315678afecb367f032d93F642f64180aa3` and the gateway waits for it, a CI workflow for release pull requests, and the first binary, `cmd/gateway`. It reads `ALLOWANCE_DATABASE_URL`, `ALLOWANCE_HTTP_HOST` (default `127.0.0.1`; the container image sets `0.0.0.0`), `ALLOWANCE_HTTP_PORT` and the required `ALLOWANCE_JWT_KEY` and `ALLOWANCE_MASTER_KEY` (`internal/config`). At start it applies the embedded migrations (`db/migrations`, one schema file with every table of the data model, ADR 0022) and exits if it cannot. It serves `/healthz` and `/readyz` (a two-second Postgres ping) and the `/v1` REST API (`internal/api`, contract in `openapi.yaml`, ADR 0021): owner sign-up, login (15-minute HS256 token) and `GET`/`PATCH /v1/owners/me` (ADR 0023). Every `/v1` request passes four middlewares in order: a 1 MiB body limit, a bearer-token guard (deny by default, two public routes), an owner scope (an unknown, malformed or another owner's agent or purchase ID is a 404) and idempotency, which claims the `Idempotency-Key` row in the transaction the handler writes through and stores the reply with the change (ADR 0024). The agent routes are built (ADR 0014): create an agent with its own wallet key (sealed with `ALLOWANCE_MASTER_KEY`) and an `alw_` key shown once, list, read, change rules or freeze, rotate the key, close; stored idempotency replies are sealed. The purchase routes list an agent's purchases and read one with its decision detail (rule, values, raw detail; never the sealed payment). The rules service is built (ADR 0015): `internal/budget` checks frozen, expired, seller, category, per-purchase cap, daily limit and wallet funds in one transaction behind the agent row lock, reserves the amount, and commits or releases the reservation by purchase; a rule decline is stored as a `declined` purchase with its rule and values and replays unchanged; `internal/reasons` holds the eleven reasons with their retry flags. The wallet is built (ADR 0016): `internal/wallet`'s `Chain` reads the token's EIP-712 domain, returns a wallet's balance (cached for 5 seconds, `Invalidate` to drop it; it is the balance reader the rules service needs) and signs an EIP-3009 authorization with the nonce `keccak256(purchase ID)`; `internal/x402` reads `PAYMENT-REQUIRED` and builds `PAYMENT-SIGNATURE` for the exact scheme. A sample seller (`examples/seller`, a Compose service on the Compose network only) answers 402, then settles a signed payment through Anvil's unlocked account and answers 200. `ALLOWANCE_CHAIN_RPC_URL`, `ALLOWANCE_CHAIN_ID` and `ALLOWANCE_TOKEN_ADDRESS` are read by the gateway, which dials the chain with them. The x402 pay flow is built (ADRs 0017 and 0018): `internal/purchases`' `Service.Pay` checks the URL (`https`, or `http` only for a host in `ALLOWANCE_SELLER_HTTP_HOSTS`), asks the seller, reserves, checks the payee against the owner's record, signs, stores the sealed payment and moves the purchase to `paying` in one transaction, and only then sends the payment; it settles by the seller's confirmation or by reading `authorizationState`, and answers from the stored row, so a replay or a concurrent duplicate returns the first result and pays once. A `Reconciler` the gateway starts runs every 30 seconds: it expires a purchase that stayed `reserved` for two minutes and settles a `paying` one ten seconds after its window by reading the token, and it never sends a payment. `internal/reasons` also maps HTTP statuses and transport errors; `budget.CommitIn` and `ReleaseIn` run on the caller's transaction. The MCP server is built (ADR 0019): `internal/mcp` serves `/mcp` over stateless Streamable HTTP with the official Go SDK (v1.9.0), outside the `/v1` group. The SDK's bearer middleware checks every request's agent key with `agents.Authenticate` (every bad key is the same 401; frozen and expired agents connect), and the verified agent reaches the tool through the token info. `get_budget` reads the rules, the day's counter, open wallet reservations and the token balance; `pay_x402` takes only `url`, `request_id`, `method` and `body` (the schema allows nothing else) and wraps `Service.Pay`; `list_purchases` reads the agent's own rows. The seller's reply is returned only as `seller_response`, cut at 32 KB again, and failures are fixed sentences. The activity log and `finish_task` are not built. The scripted runner and the pages are built (ADRs 0020, 0025 and 0026): `internal/scenario` reads YAML scenario files (`scenarios/`, B4, B5, B6 and B9) and `cmd/runner --brain=script` runs them as MCP clients holding each scenario agent's own key, after creating and funding the agents through the owner API and Anvil's unlocked account; a `fault` step pauses a Compose service, and the sample seller's `/hold` path gives B9 a payment that expires. `make demo` runs B4 against `make up`. `cmd/allowancectl` manages agents from a terminal. `internal/web` serves the sign-up, log-in and agents pages in front of the router and calls it in process (session token in an HttpOnly SameSite=Strict cookie, a fresh Idempotency-Key per form, `templ` v0.3.1020 and vendored htmx), and stored idempotency replies are swept after 24 hours. Task A3.1 adds the seller descriptor (ADR 0032): `internal/purchases` reads `GET /v1/merchant` before the first call to a host and stores it in `seller_descriptors` for an hour (a 404 is stored as no descriptor; an unreadable one refuses the payment), passes its category into the rules, checks the 402 payee against its `pay_to` when the owner has none on file, and, for a seller that offers `deliver_to`, writes the POST body itself (the owner's delivery address, else the agent's wallet). `ALLOWANCE_ENV` (`local` or `production`) gates `ALLOWANCE_SELLER_HTTP_HOSTS`. `deploy/compose/compose.shop3.yml` adds Shop3 from `../shop3` to the stack on the same Anvil and token (`make up COMPOSE_EXTRA=...`), `scenarios/nft.yaml` buys NFTs from it, and `make test-e2e-shop3` runs the scenario (build tag `shop3`). Designed: the full v1 spec (private) with an epic order of core and wallet payments, then tasks and brains, then paying shop3 from the wallet, then the issuer connection and card checkout, then both sources together. Roughly 16 working days of design; agents are expected to compress that heavily. CI exists but runs only on release pull requests (ADR 0006) and has not run on GitHub yet: GitHub offers a manual run only for a workflow already on `main`.

**Dependencies on the other two systems** (these gate the card path):
- Drizzle: the agent API (create agent, allocate and return funds, card), API clients with scopes and a token endpoint, the acquirer API for one-time payment tokens, merchant fields in authorization, and the `agent` event topic.
- shop3: the checkout session API (card path, needs shop3's checkout, MCP and acquirer adapter built) and the NFT purchase API (x402).

## 3. Decision log

Status: **Accepted** (an ADR exists), **Decided** (settled in the private spec or by the owner, ADR still to write), **Proposed** (not yet confirmed; needs a yes or a change), **Superseded**.

"Options not picked" is filled in where the reason was recorded. "(not recorded)" means the alternative was not written down: add it when the ADR is written.

| # | Decision | Status | Options not picked | Why | Cost to change |
| --- | --- | --- | --- | --- | --- |
| ADR 0001 | Apache-2.0 licence | Accepted | MIT | Patent grant; matches Drizzle | Low |
| ADR 0002 | The design spec stays private; committed files must stand alone and not cite spec section numbers or its decision and requirement IDs | Accepted | Publish the spec | Keeps the repo readable without a private file | Low |
| ADR 0003 | Git hooks and agent setup (`.claude/`, `CLAUDE.md`, lefthook) stay local | Accepted | Commit them | Personal tooling is not part of the product | Low |
| ADR 0004 | Governance-first skeleton: the first commit has rules and licence only; CI, Makefile, Compose arrive with the step that needs them | Accepted | Scaffold everything up front | No placeholder code | Low |
| ADR 0005 | Acceptance scenario and safety property IDs (B and P) are public, in `docs/acceptance.md` (amends 0002) | Accepted | Keep them private | Lets docs reference test scenarios | Low |
| ADR 0006 | CI runs only on release pull requests into `main`; per-task checks run locally; `make smoke` run by hand | Accepted | CI on every PR | Saves time on a solo project; mirrors Drizzle's earlier rule | Medium: add CI later |
| ADR 0007 | The all-three scenarios (B10 to B21) are checked twice: against fakes in every task, and against the real stacks in `make smoke` before a release | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | See the ADR's Considered Options | Many pass conditions (a hold on a sub-account, a zero trial balance) can only be seen in Drizzle and Pour; fakes keep every task fast | Low |
| ADR 0008 | The issuer connection is checked every five minutes (configurable); a refusal or missing agent scope marks it broken, a timeout leaves it as it was | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | See the ADR's Considered Options | Card payments use the network's one-time token, so a revoked key would otherwise go unnoticed | Low |
| ADR 0009 | Foundry (`forge`, `anvil`, `cast`) runs from the pinned `ghcr.io/foundry-rs/foundry:v1.10.1` image, as in Drizzle and Pour; `templ` is pinned in `./bin` by `make tools`. Amended by ADR 0020 (the version is v0.3.1020, because newer ones need Go 1.26) | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | Install Foundry locally; a `go tool` directive | Nothing installed globally; one Foundry version across the three repos | Low |
| ADR 0010 | Local ports on 127.0.0.1: Postgres 5433, Anvil 8546, HTTP 8081, each overridable (`ALLOWANCE_PG_PORT`, `ALLOWANCE_ANVIL_PORT`, `ALLOWANCE_HTTP_PORT`); the three repos are developed in parallel | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | One shared Postgres; random host ports | The three stacks run side by side and each still runs alone | Low |
| ADR 0011 | A by-hand Base Sepolia smoke test (task A3.2, `make smoke-testnet`) with Circle's testnet USDC and faucet-funded test wallets | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | Wait for Drizzle and Pour's demo milestone; run it in CI | Proves early that switching chains is configuration only | Low |
| ADR 0012 | Go libraries and tools pinned: pgx, sqlc, goose, Chi, oapi-codegen, testcontainers, rapid, golangci-lint, OpenTelemetry; tools installed into `./bin`; images `postgres:18.7-trixie`, `golang:1.25.4-bookworm`, `alpine:3.22.2`. Amended by ADRs 0021 (runtime pin) and 0022 (goose as a library) | Accepted (picked on Denton's delegation, 2026-12-05) | `database/sql` with `lib/pq`; an ORM; golang-migrate; a full web framework; a second language for the runner | Same versions as Drizzle and Pour where shared, so the repos upgrade together | Low |
| ADR 0013 | `MockUSDC`: one hand-written file (ERC-20, 6 decimals, open mint, EIP-3009, domain `USDC`/`2`); `forge-std` v1.17.0 as a test-only submodule; `solc` 0.8.39; deployed once by a one-shot Compose service at a fixed address; forge tests run in a Docker image | Accepted (picked on Denton's delegation, 2026-12-05) | OpenZeppelin; Circle's FiatToken source; an Anvil genesis or state file; a vendored `forge-std`, Soldeer, or no test library | A hundred lines beat a second Solidity dependency, and the deploy step shows how the chain is set up | Low |
| ADR 0014 | Wallet keys in a software keystore (AES-256-GCM, key derived from `ALLOWANCE_MASTER_KEY` with HKDF per purpose) behind `Keystore` and `Signer`; `go-ethereum` v1.17.11 for secp256k1; `alw_` agent keys stored as SHA-256 and checked by `Authenticate`; every stored idempotency reply is sealed; sellers matched by host name without port | Accepted (picked on Denton's delegation, 2026-12-05) | Envelope keys per agent; a cloud key service; plain stored replies; a slow hash for agent keys; host and port matching | One master key and the standard library keep it small, and the interfaces let an HSM replace it | Medium |
| ADR 0015 | Rules live in the gateway and an issuer's limits are a second layer: check-and-reserve is one transaction behind the agent row lock; the daily update is conditional and overflow-safe and is lowered again if the funds check fails; rule declines are stored as `declined` purchases with rule and values and replay unchanged; a balance-read failure is an error and writes nothing; commit and release are keyed by purchase and repeatable; open reservations are read before the balance; `internal/reasons` holds the eleven reasons and retry flags | Accepted (picked on Denton's delegation, 2026-12-05) | Unrecorded declines; funds read before the lock; a balance column; a savepoint; a failed balance read as a decline | An agent can never pass a limit however its payments interleave, and a decline can be explained and replayed later | High |
| ADR 0016 | The x402 v2 exact-scheme client is written here (`internal/x402`, `internal/wallet`): option choice, strict parsing of seller headers, domain read from the token, nonce = `keccak256` of the purchase ID text, `validAfter` 0 and `validBefore` at most 60 s ahead, 5-second balance cache with `Invalidate`; a sample seller in `examples/seller` that settles through Anvil's unlocked account | Accepted (picked on Denton's delegation, 2026-12-05) | A third-party x402 SDK; the nonce from the 16 UUID bytes; `validAfter` in the past; `apitypes` typed-data hashing; a seller with its own key | The protocol part is small and a strict hand-written parser suits untrusted headers; the signing is checked against an outside implementation and the real token | Medium |
| ADR 0017 | One small set of decline reasons: the eleven stay, `pending` and `free` are result statuses; HTTP and transport tables live in `internal/reasons`, chain and budget errors are mapped in `internal/purchases`, card and issuer tables wait for the card rail; a failure with no row retries with the same request ID, a stored terminal result is replayed for ever and `retryable` on it means a new request ID, `pending` retries with the same one, `paid_no_delivery` is never retryable; messages are gateway sentences built from the rule, reason and numbers | Accepted (picked on Denton's delegation, 2026-12-05) | A twelfth reason for pending; mapping by the seller's text; letting `paid_no_delivery` follow the HTTP status; one table for everything | An agent can act on a reason, and no seller or node text can steer it | Low |
| ADR 0018 | Amounts, payees and the token come only from the seller's 402 offer and the owner's record; plain `http` only for hosts in `ALLOWANCE_SELLER_HTTP_HOSTS` (no implicit localhost); no redirects, 1 MiB read and 32 KB stored; the payee check runs after the reserve and declines atomically; the sealed payment is stored before the second request is built; settlement by the seller's confirmation or `authorizationState`, expiry ten seconds after `validBefore`; the reconciler never resends; no private-address guard (a known limit) | Accepted (picked on Denton's delegation, 2026-12-05); the `local` flag and the payee source are amended by ADR 0032 | A `local` mode flag; implicit loopback; payee check before the reserve; a reconciler that resends; following redirects | One explicit switch for `http`, and a signed payment can only go where the agent's URL said | Medium |
| ADR 0019 | The official MCP Go SDK v1.9.0, stateless Streamable HTTP with JSON replies, SDK bearer middleware over `agents.Authenticate` on every request, `/mcp` outside `/v1`; three tools with typed outputs, no amount, payee or address input, seller reply as `seller_response` cut at 32 KB, failures as fixed sentences | Accepted (picked on Denton's delegation, 2026-12-05) | `mark3labs/mcp-go` or a hand-written JSON-RPC handler; sessions or SSE streams; `/mcp` inside `/v1` | The official SDK tracks the protocol and checks input against the schema; stateless makes the per-call key check the only design | Low |
| ADR 0020 | Allowance ships an API, a CLI and plain pages: `internal/web` is a thin in-process client of the REST API, the session token lives in an HttpOnly SameSite=Strict cookie renewed while the owner is active, forms carry their own Idempotency-Key, CSRF is `http.CrossOriginProtection`, a strict CSP; `templ` v0.3.1020 (library and CLI) and htmx 2.0.11 vendored; `allowancectl` for agents; the combined dashboard lives in Drizzle and Pour | Accepted (picked on Denton's delegation, 2026-12-05) | Pages that call the services directly; Go 1.26 with templ v0.3.1118; a server-side session table; a hand-made CSRF token | One place for validation, scoping and idempotency; v0.3.1020 builds on the module's Go 1.25.4 | Low |
| ADR 0021 | REST API skeleton: OpenAPI 3.0.3 contract first; `oapi-codegen` v2.9.0 with `models` and `chi-server`; `oapi-codegen/runtime` pinned at v1.8.0 (v1.9.x needs Go 1.26); error body `{reason, message}`; deny-by-default guard with two public routes; owner scope answers 404 alike for unknown, malformed and foreign IDs; unbuilt routes are reserved and answer 501 | Accepted (picked on Denton's delegation, 2026-12-05) | Move to Go 1.26 for the strict server; hand-written routing; authenticating in the generated wrapper's middleware | Keeps Go 1.25.4 and the same pin as Shop3 and Drizzle; the status codes come out right | Low |
| ADR 0022 | The gateway runs its own migrations at start (goose v3.27.0 as a library, embedded files, session lock) and exits if it cannot; one schema file holds every table; one database per test on one container | Accepted (picked on Denton's delegation, 2026-12-05) | The goose CLI in a Compose step; a migration per task; starting with the database down | A self-contained binary, and tests need no extra tool | Low |
| ADR 0023 | Owner sign-in: argon2id (19456 KiB, 2 passes, PHC string, four at a time), HS256 tokens for 15 minutes (`golang-jwt/jwt` v5.4.0), `ALLOWANCE_JWT_KEY` of 32 bytes or more; login failures look alike; ASCII lowercase emails | Accepted (picked on Denton's delegation, 2026-12-05) | bcrypt; long-lived tokens or refresh; RS256 | Standard and easy to explain; the limits are listed in the ADR | Low |
| ADR 0024 | Idempotency keys on every mutating REST call (login exempt): scoped per owner, claimed by an insert in the request transaction, reply stored with the change and sent after commit, only 2xx stored, same key with different bytes is 409, keyed HMAC fingerprint, one connection per request. Amended by ADR 0014 (stored replies are sealed) | Accepted (picked on Denton's delegation, 2026-12-05) | A separate claim transaction; an advisory lock; a plain SHA-256 fingerprint; storing every status | The key can never be stored without its change, and a concurrent duplicate waits for the first | Medium |
| ADR 0025 | Scenarios are YAML files (`scenarios/b4.yaml`, `b5`, `b6`, `b9`) of agents and steps, run by `internal/scenario` through `runner --brain=script` and by the end-to-end tests: the runner creates and funds its own agents, matches a subset of each tool result (`<nonempty>`, `<absent>`), repeats calls (`times`, `parallel`), and injects faults with `docker compose pause`; the seller's `/hold` path gives B9 its expired payment; `go.yaml.in/yaml/v3` v3.0.5 | Accepted (picked on Denton's delegation, 2026-12-05) | Tool calls only with the CLI creating the agent; a fault proxy or new image; moving Anvil's clock; JSON files | One file is the whole scenario, so the test and the demo cannot differ | Low |
| ADR 0026 | Stored idempotency replies are kept 24 hours and swept hourly; a key reused after that is a new request. Amends ADR 0024 | Accepted (picked on Denton's delegation, 2026-12-05) | Keeping a claim with no reply; dropping key-bearing replies after the first read | A reply can hold an agent key, so it should not live for ever | Low |
| ADR 0032 | The gateway reads a seller's `GET /v1/merchant` descriptor before the first call (host and port from the agent's URL; row keyed on that host and port, shared, fresh for one hour; a 4xx or a 200 body not starting with `{` is an empty row, a 5xx, timeout, unreadable or bad value refuses with `seller_error` and stores nothing); its category feeds the rules, its `pay_to` is the payee check when the owner has none on file, and a descriptor that offers `deliver_to` makes the gateway write the POST body itself (owner's delivery address, else the agent's wallet); `ALLOWANCE_ENV` (`local` or `production`, default `production`) and plain-http seller hosts only in `local` | Accepted (picked on Denton's delegation, 2026-12-06) | Fail open on an unreadable descriptor; read it when the owner adds the host; cache for ever; strip `deliver_to` from the model's body | The descriptor binds the payee and the delivery address, so a seller that has one is never paid on host alone | Medium |
| ADR 0033 | Shop3 joins the stack through `deploy/compose/compose.shop3.yml` (`make up COMPOSE_EXTRA=...`), which `extends` Shop3's own services from `../shop3` (or `SHOP3_DIR`), runs its Postgres as `shop-postgres`, uses this repo's Anvil and `MockUSDC`, and deploys only `ShopNFT`; the end-to-end test that needs it has the build tag `shop3` and the target `make test-e2e-shop3` | Accepted (picked on Denton's delegation, 2026-12-06) | Shop3 in the base file; copy its services; skip the test when Shop3 is absent | The base stack still runs alone, and Shop3's settings are never copied here | Low |
| Brains | Three interchangeable agent brains (LLM, scripted, other) behind one interface | Decided | One fixed brain | Lets tests be deterministic and demos use real LLMs | Low |
| Wallet and card | Every agent has its own USDC wallet; Drizzle adds a card; the seller decides which one pays; `get_budget` shows both | Decided | Card only; wallet only | Shows both on-chain and card payment paths | High |
| Accounts | Separate owner accounts, linked to Drizzle by an API key pair; tenancy by owner | Decided | A shared login with Drizzle | A gateway never holds the owner's password | High |
| Agent key | The `alw_` agent key is the bearer token itself (stored as a SHA-256 hash), no token exchange | Accepted (ADR 0014) | A JWT exchange for agents | Fewer moving parts for a demo | Medium |
| x402 client | x402 v2, exact scheme, client written in this repo | Decided 2026-12-04 | A third-party x402 library | The protocol is small and the SDKs keep changing | Medium |
| Language | Go everywhere; the LLM runner is provider-neutral | Accepted (ADR 0012) | A second language for the runner | One toolchain for agents to debug | Medium |
| Delivery address | The gateway hard-codes where an NFT goes: the owner's delivery address, else the agent's wallet | Decided 2026-12-04 | Let the model choose | A prompt injection cannot redirect goods | Low |
| Card custody | The gateway holds the card and swaps it for a one-time token | Proposed | The agent holds the card | The agent's brain never sees card data | High |
| Source of truth for price and payee | Amounts and payees come from the seller's record, not from the model | Accepted (ADR 0018) | Trust the model's numbers | Prompt-injection defence | Medium |
| Two layers of rules | Rules live in the gateway; the issuer's limits are a second layer | Accepted (ADR 0015) | Rules in one place only | Defence in depth, but rules can drift (listed as a risk) | Medium |
| Decline reasons | Eleven reasons, each with a retry flag | Accepted (ADRs 0015 and 0017) | Raw issuer codes | An agent can act on a reason | Low |
| Seller support | The pay tools work with any seller that follows the protocol | Accepted (ADR 0018) | shop3 only | Shows the gateway is general | Low |
| Wallet key | A software keystore first (AES-256-GCM behind `Keystore` and `Signer` interfaces), a smart account later | Accepted (ADR 0014) | A smart account with an on-chain cap now | Fast to build; the interface keeps the upgrade open | Medium |
| Surfaces | Allowance ships an API, a CLI and plain pages; the combined dashboard lives in Drizzle | Proposed | A full dashboard here | Keeps this repo small | Low |
| Agent credential in Drizzle | None: the integrator acts for the agent with the owner's API client | Proposed | One key per agent | One secret per owner | Medium |
| Drizzle connection | One connection per owner | Proposed | One per agent | Simpler to link and revoke | Medium |
| Money | `int64` micros, no floats; decimal strings in JSON; UUIDv7 IDs | Decided | Floats; integer cents | Exact arithmetic with room for sub-cent prices | High |
| Check and reserve | One Postgres transaction per purchase (row lock plus conditional update on the day's usage) | Decided | Read the limit, then spend | Closes the race between check and spend | High |
| Retry safety | Deterministic payment nonce from the purchase ID; purchase ID is the idempotency key to the shop | Decided | A random nonce | A retry cannot pay twice | High |
| Daily limit | Counted across both sources (wallet and card) | Decided | Separate limits per source | One budget per agent | Medium |
| Task limits | 30 steps, 5 minutes and a cost cap per task | Decided | No limits | Stops runaway agents | Low |
| Owner login | argon2id passwords and a 15-minute JWT | Decided | bcrypt; long-lived tokens | Standard, easy to explain | Low |
| Reconciler | A 30-second reconciler finishes stuck purchases | Decided | Manual repair only | Crash safety | Low |

### Decisions made elsewhere that affect this repo

Settled during the Drizzle and Pour milestone 2 interview on 2026-12-04 (see that repo's file for the options and reasons):
- Drizzle builds the agent funding postings in its ledger now, and all its agent hooks inside milestone 2. Allowance's card path depends on them.
- Drizzle's account service gets a minimal real create, freeze and close agent path in milestone 2; API clients and the rest follow right after.
- Drizzle's authorization checks the daily limit in its own policy service and checks funds atomically in the ledger when it places the hold.

## 4. How a decision is recorded here

1. Interview or decide; for a choice with more than one reasonable option, list the options with pros and cons first.
2. After confirmation, write the ADR (`docs/adr/NNNN-title.md`, status `accepted`) and add or update its row above.
3. If it changes a component or flow, update section 2 and the ecosystem diagram in section 1.
4. Add a changelog line.

## 5. Open questions and pending decisions

- Which LLM library for the runner, where its API key lives, and the default cost cap.
- When the wallet becomes a smart account with an on-chain cap.
- How a wallet is funded from Drizzle (needs a Drizzle withdrawal feature).
- An OAuth connect flow instead of a pasted key pair (planned later).
- Whether the hosted demo runs real LLM agents.
- Whether a card-only agent can be created directly from Drizzle's dashboard.
- Names still open: `gateway`, `runner`, the `agent` topic.
- Several rows above are Proposed; each needs a yes and an ADR before the task that depends on it.

## 6. Risks

- Three repos compete for time with the Drizzle core.
- Rules held in two places can drift.
- x402 and MCP SDKs keep changing.
- A prompt injection finds a path no rule covers.
- Wallet key leakage from the software keystore (testnet only).
- Card numbers held by the gateway look like bad practice (synthetic numbers only).
- Model cost on a hosted demo; faucet limits.
- The private spec and the public docs can drift; hooks and the secret scan are local only.

## 7. Glossary

- **Foundry:** the Solidity toolkit: `forge test` runs contract tests, `anvil` runs a local chain, `cast call` reads a contract.
- **Base Sepolia:** Base's public test network (chain 84532), where USDC comes free from Circle's faucet.
- **x402:** a way to pay over HTTP. The seller replies "402 payment required" with a price; the buyer signs a payment and retries.
- **EIP-3009:** a USDC feature that lets a holder sign a transfer that someone else submits, so the signer needs no gas.
- **MCP:** Model Context Protocol, how an AI agent discovers and calls tools.
- **Idempotency key:** a label on a request so sending it twice has the effect of once.
- **Reconciler:** a background job that finds half-finished work and completes or undoes it.
- **Sub-account:** a ledger account under an owner's account that holds one agent's money.

## 8. Changelog

| Date | Change |
| --- | --- |
| 2026-12-04 | File created from the repo's ADRs and private spec, and the ecosystem review. |
| 2026-12-04 | Synced with ADRs 0007 and 0008 and `docs/acceptance.md`, which landed after the file was created. |
| 2026-12-04 | Sprint 1 decisions (pickforme, confirmed): ADRs 0009 to 0011. |
| 2026-12-05 | Task A1.1: ADR 0012 (Go libraries and tools), the Makefile, Compose stack, CI workflow and the first gateway with health checks; State paragraph updated. |
| 2026-12-05 | Task A1.2: ADR 0013 (`MockUSDC`, `forge-std`, the deploy step), `contracts/`, the `token-deploy` Compose service and `make test-contracts`; State paragraph updated. |
| 2026-12-05 | Task A1.3: ADRs 0021 to 0024 (REST skeleton and runtime pin, migrations at start, owner sign-in, idempotency keys), the schema, `internal/api`, `internal/owners`, `internal/db`; State paragraph and the decision log updated. |
| 2026-12-05 | Task A1.4: ADR 0014 (keystore, signer, agent keys, sealed idempotency replies), `internal/wallet`, `internal/agents`, `internal/money`, the agent routes, `ALLOWANCE_MASTER_KEY`; State paragraph and the decision log updated. |
| 2026-12-05 | Task A1.5: ADR 0015 (rules live in the gateway, check-and-reserve in one transaction, recorded declines), `internal/budget`, `internal/reasons`, `pgregory.net/rapid` for the P1 and P2 property tests; State paragraph and the decision log updated. |
| 2026-12-05 | Task A1.6: ADR 0016 (the x402 v2 client written here, signing, balance cache), `internal/x402`, `internal/wallet` (`Chain`), `internal/chaintest`, `examples/seller`, the chain settings and the seller Compose service; State paragraph and the decision log updated. |
| 2026-12-05 | Task A1.7: ADRs 0017 and 0018 (decline reasons and results; amounts, payees and the token come from the seller and the owner), `internal/purchases` (`Service.Pay`, the reconciler), the purchase read routes, `budget.CommitIn` and `ReleaseIn`, `wallet.Chain.AuthorizationUsed`, `ALLOWANCE_SELLER_HTTP_HOSTS`; the purchase routes replace the last 501 stubs, so the `not_implemented` reason is gone (ADR 0021 stays as the record); three Proposed rows settled; State paragraph and the decision log updated. |
| 2026-12-05 | Task A1.8: ADR 0019 (MCP server), `internal/mcp` (`NewHandler`, `get_budget`, `pay_x402`, `list_purchases`), `/mcp` mounted outside `/v1` through `api.Deps.MCP`, `github.com/modelcontextprotocol/go-sdk` v1.9.0; the open question about the MCP SDK version is settled; State paragraph and the decision log updated. |
| 2026-12-05 | Task A1.9: ADRs 0020 (API, CLI and plain pages; `templ` pinned at v0.3.1020, amending ADR 0009), 0025 (YAML scenario files, the scripted runner, fault injection) and 0026 (stored replies kept 24 hours), `internal/scenario`, `internal/ownerclient`, `internal/devchain`, `internal/web`, `cmd/runner`, `cmd/allowancectl`, `scenarios/`, `make demo`, the seller's `/hold` path, `github.com/a-h/templ` v0.3.1020 and `go.yaml.in/yaml/v3` v3.0.5 (now direct); State paragraph and the decision log updated. |
| 2026-12-06 | Task A3.1: ADRs 0032 (the seller descriptor, `ALLOWANCE_ENV`; amends ADR 0018) and 0033 (the Shop3 override and its e2e tag), `internal/purchases/descriptor.go`, `db/queries/sellers.sql`, the Shop3 Compose override, `scenarios/nft.yaml`, `make test-e2e-shop3`, `ownerclient.SetDeliveryAddress`; State paragraph and the decision log updated. |
