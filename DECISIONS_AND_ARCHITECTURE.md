# Allowance: decisions and architecture

This file describes the system as it is built, the decisions behind it, the risks and the questions still open. Every decision is recorded as an ADR in [`docs/adr/`](docs/adr/README.md); section 3 lists them all. The README has the quick start; [`docs/reference.md`](docs/reference.md) has the REST API, the MCP tools and the settings, and [`docs/development.md`](docs/development.md) has the checks and the hosting.

Last updated: 2026-12-07.

## 1. The ecosystem

Three systems are meant to work together. Each runs alone; connecting them is configuration. The diagram of the three is in the [README](README.md).

| System | Role | Repo |
| --- | --- | --- |
| **Allowance** (this repo) | Spending gateway for AI agents: a wallet and rules for each agent, and payments to sellers on the agent's behalf | `allowance` |
| **Drizzle and Pour** | Card issuer processor: real-time authorization (Drizzle), clearing, USDC settlement and treasury (Pour). Allowance's first issuer | [`drizzle-and-pour`](https://github.com/Dentsun/drizzle-and-pour) |
| **Shop3** | A storefront for AI agents: goods in USD by card through checkout sessions, and NFTs in USDC over x402 | [`shop3`](https://github.com/Dentsun/shop3) |

The edges, from this repo's side:

- An agent calls Allowance over MCP with its `alw_` key. An owner uses the REST API and the pages.
- Allowance calls Drizzle's accounts API with the owner's API client (the owner pastes its client ID and secret): sub-accounts, allocations, returns, cards, balances and `/v1/me`. A card payment also sends a one-time token to the payment provider the operator lists in `ALLOWANCE_PAYMENT_PROVIDERS`. In the combined smoke stack that provider is Drizzle's network simulator.
- Allowance calls Shop3 for checkout sessions (read and complete), for orders (refunds), for each seller's `GET /v1/merchant`, and pays Shop3's NFT sales over x402.
- Shop3 charges cards through Drizzle's acquirer API. This is Shop3's edge, not Allowance's.
- Drizzle never calls Allowance, and Shop3 never calls Allowance.

The bar for the whole ecosystem: this is a portfolio project on testnet with no clients. Security is not hardened to production level, and small edge cases can wait. It must show sound system design, a path to scale, and the stated properties: idempotency, atomic checks and money invariants.

## 2. Allowance in one page

**Purpose.** An owner creates an agent and sets its rules: a cap per purchase, a daily limit across both funding sources, the sellers it may pay, blocked categories, an expiry. Each agent gets a USDC wallet. An owner can also connect a card issuer, which gives the agent a sub-account, an allocation and a card. The agent is an MCP client with an `alw_` key. It can spend only through the gateway, and the gateway enforces the rules.

**Actors.** The owner (signs up, sets rules, gives tasks, freezes, closes, moves money). The agent (an MCP client; its brain is a model, a script or an outside client). The operator (configures the gateway, runs the reset, asks why a payment was declined). The seller or shop (an x402 seller, or a Shop3 checkout).

**Components.** One Go module, five binaries and a set of packages.

| Binary | What it is |
| --- | --- |
| `cmd/gateway` | The service: REST, MCP, pages, background loops, migrations at start |
| `cmd/runner` | An agent brain for tests and demos: `--brain=script` runs a scenario file; `--brain=llm` drives a queued task with a model |
| `cmd/allowancectl` | The owner's terminal client |
| `cmd/resetdemo` | The nightly hosted reset (in the gateway image) |
| `cmd/fakeissuer` | The fake Drizzle-shaped issuer, for the end-to-end tests |

Packages: `internal/mcp` (the agent tools and the task gate), `internal/api` (REST, runner routes, idempotency, rate limits), `internal/web` (the pages, which call the API in process), `internal/budget` (rules, check-and-reserve, the balance reader), `internal/purchases` (payments, card checkout, the reconciler, withdrawals, the faucet, refunds), `internal/tasks`, `internal/links` and `internal/connections` (the issuer link and its background check), `internal/wallet` and `internal/x402` (keys, EIP-3009 signing, the relayer, the x402 client), `internal/issuer` (the issuer interface, with `drizzle`, `fake` and `issuertest`), `internal/db` (sqlc over `db/migrations`), `internal/ratelimit`, `internal/secretscan`, `internal/telemetry`, `internal/scenario` and `internal/brain` (the two runners), `internal/reasons` (the decline reasons).

```mermaid
flowchart LR
    Agent["agent (MCP client)"] --> MCP["internal/mcp<br/>tools and task gate"]
    Owner["owner (browser or CLI)"] --> Web["internal/web<br/>pages"]
    Web -- "in process" --> API["internal/api<br/>REST and runner routes"]
    Owner --> API
    MCP --> Services["budget, purchases,<br/>tasks, links"]
    API --> Services
    Services --> DB[("PostgreSQL<br/>internal/db")]
    Services --> Wallet["internal/wallet, internal/x402<br/>signing and balances"]
    Services --> Issuer["internal/issuer/drizzle<br/>sub-accounts, card, balance"]
    Services --> Peers["sellers, shops and<br/>payment providers over HTTP"]
    Wallet --> Chain["USDC chain RPC<br/>Anvil or Base Sepolia"]
    Issuer --> DrizzleAPI["Drizzle accounts API"]
    Background["background loops<br/>reconciler, task sweep, issuer check,<br/>link sync and link recovery"] --> Services
```

**Stack.** Go 1.25.4. PostgreSQL 18 with `pgx` v5, `sqlc` and `goose` (migrations run by the gateway at start, ADR 0022). The official MCP Go SDK v1.9.0 over stateless Streamable HTTP (ADR 0019). Chi with `oapi-codegen` v2.9.0 against an OpenAPI 3.0 contract (ADR 0021). `go-ethereum` v1.17.11 for secp256k1. Foundry (`anvil`, `forge`) from a pinned image, and a hand-written `MockUSDC` that implements EIP-3009 (ADRs 0009 and 0013). `templ` v0.3.1020 and htmx 2.0.11, vendored (ADR 0020). `anthropic-sdk-go` v2.18.0 for the LLM runner (ADR 0042). OpenTelemetry (`otelhttp` v0.70.0, ADR 0043). Playwright 1.65.2 for the page tests (ADR 0054). Kustomize and k3d for the hosted base (ADRs 0059 and 0061). Money is `int64` micros; JSON amounts are decimal strings with a currency; IDs are UUIDs.

**Surfaces.**
- MCP at `/mcp`, outside `/v1`, authenticated by the agent's key. Six tools: `get_budget`, `pay_x402`, `pay_checkout`, `list_purchases`, `start_task`, `finish_task`. None takes an amount, a payee, a card or an address.
- REST under `/v1`: owners, sessions, agents and their rules, the issuer link and its allocations and returns, balances, purchases, withdrawals, tasks, the activity log (also as server-sent events), and issuer connections. The contract is `internal/api/openapi.yaml`.
- Runner routes under `/runner`: claim a queued task, and report a step's cost.
- Pages: sign-up, log-in, the agents overview, each agent's page and the connections page. They work without JavaScript; only the live log needs a small script.
- `allowancectl`, for the owner's terminal.

**Payments.**
- `pay_x402` (ADRs 0016 to 0018 and 0032): the gateway reads the seller's descriptor, asks for the URL, reads the 402 offer, reserves the amount in USDC micros, checks the payee against the owner's record or the descriptor, signs an EIP-3009 authorization with a nonce derived from the purchase ID, stores the sealed payment, and sends it again. A replay of the same request ID returns the first result; a different url, method or body under that ID is refused with a tool error, and nothing is paid or written (ADR 0067). The seller's reply is stored before settlement; an expired payment names a seller refusal (ADR 0068).
- `pay_checkout` (ADR 0036): the gateway reads the descriptor, requires a card link, reads the shop's checkout session, looks up the session's provider in the operator's list, reserves the total in USD micros, asks the provider for a one-time token bound to the merchant, the session, the amount and four and a half minutes, stores the token sealed, and completes the session with the purchase key.
- Both paths run check-and-reserve in one Postgres transaction: the agent's row is locked, the rules are checked, the reservation is written and the day's counter is raised by a conditional update (ADR 0015). Wallet and card share one counter.
- The reconciler runs every 30 seconds. It expires a purchase left `reserved` for two minutes, settles a payment by reading the token's `authorizationState` with the seller's stored reply, pages through every due purchase (ADR 0068), replays a card completion that was not clear, sends faucet grants through the relayer, and confirms or fails withdrawals. It never resends a payment. An hourly pass reads Shop3's orders, and a refund releases its reservation once (ADR 0046).

**States** (from the schema).
- Purchase: `reserved`, `paying`, then `approved`, `declined`, `expired`, `paid_no_delivery` or `refunded`. A declined purchase is kept with its rule and numbers.
- Reservation: `reserved`, then `committed` or `released`.
- Task: `queued`, then `running`, then `done`, `stopped`, `failed` or `limit_reached`. At most one open task per agent.
- Issuer link: `pending` (the intent, before the issuer call), `active`, `closing`, `closed`. A connection (per owner and issuer): `active`, `broken`, `removed`.
- Withdrawal: `pending`, `submitted`, `confirmed`, `failed`. Faucet grant: `pending`, `sent`, `confirmed`, `failed`.

**Tasks and the log** (ADRs 0040, 0041 and 0049). An owner queues a task, or the agent calls `start_task`. Every tool call but `start_task` is one step, taken by one conditional update against the step, time and cost limits. A spent or stopped task refuses the next call before anything is paid. Each call writes one redacted row to an insert-only log, which the owner reads and streams.

**Issuer link** (ADRs 0028, 0034, 0035, 0037, 0047). The gateway syncs four rules to the issuer: the per-purchase cap and the daily limit, each floored to whole cents, and freeze and expiry. Categories and sellers stay in the gateway. Freezing, a rule change, closing and disconnecting are committed in the gateway first and sent to the issuer after the commit. A link that is not yet in step blocks card payments, and nothing else. The Drizzle adapter maps each agent to a sub-account whose reference is the gateway's agent ID. The card number is sealed in the gateway, and a reply carries only its last four digits (ADR 0057). Connecting commits a `pending` link with its opening allocation before the issuer call, so a crash after the issuer acted leaves a record; a gateway job finishes pending links older than 30 seconds every minute through the same onboarding body, and no reader takes a pending link for a link (ADR 0070).

**Balances and rate limits** (ADRs 0048, 0051, 0056, 0058 and 0063). Both balances come through one reader. Every chain read and issuer read is bounded at five seconds. A card that cannot be read shows as `unavailable`, and the wallet still answers. Sign-up and log-in are limited per client address, log-in also per email, and each agent's calls are limited by agent. The limiters live in the gateway's process.

**Hosted mode** (ADRs 0053 to 0055, 0059 to 0062 and 0064). `ALLOWANCE_HOSTED` turns on the public demo and fails closed: the gateway refuses to start with a model key set, or without an `https` public URL. The session cookie is always `Secure`. The LLM runner refuses to run. A testnet faucet pool grants each new agent 2.00 USDC, capped per day. The deployment is a Kustomize base with its own Postgres and one replica. Each night a CronJob sweeps the agents' wallets back to the faucet pool and rebuilds the schema, and another runs the demo agent.

**Known limits.** Testnet only, and not audited. Wallet keys are in a software keystore. Seller URLs have no private-address guard (ADR 0018). Rate limits assume one gateway replica. Card numbers in the gateway are synthetic numbers only. CI runs the fast job on pull requests into `dev` and `main` and the Docker jobs only on `main` or by hand (ADR 0066), so the full per-task checks run locally. The nightly reset does not scale the gateway down by itself yet (ADR 0060).

## 3. Decision log

Status: **Accepted** (an ADR exists, in `docs/adr/`), **Decided** (settled, no ADR yet), **Proposed** (needs a yes or a change), **Superseded** (replaced by a later ADR, which is named). Where a later ADR amends or supersedes part of an earlier one, the row names it.

"Options not picked" is filled in where the reason is recorded here; otherwise "See the ADR".

| # | Decision | Status | Options not picked | Why | Cost to change |
| --- | --- | --- | --- | --- | --- |
| ADR 0001 | Apache-2.0 licence | Accepted | MIT | Patent grant; matches Drizzle | Low |
| ADR 0002 | The design spec stays private; committed files must stand alone and not cite spec section numbers or its private decision and requirement IDs | Accepted | Publish the spec | Keeps the repo readable without a private file | Low |
| ADR 0003 | Git hooks and agent setup (`.claude/`, the agent's own rules file, lefthook) stay local | Accepted | Commit them | Personal tooling is not part of the product | Low |
| ADR 0004 | Governance-first skeleton: the first commit has rules and licence only; CI, Makefile and Compose arrive with the step that needs them | Accepted | Scaffold everything up front | No placeholder code | Low |
| ADR 0005 | Acceptance scenario and safety property IDs (`B` and `P`) are public, in `docs/acceptance.md` (amends 0002) | Accepted; amended by ADR 0065 (IDs are local to the repository) | Keep them private | Lets docs and tests reference scenarios | Low |
| ADR 0006 | CI runs only on pull requests into `main`; per-task checks run locally; `make smoke` runs by hand | Accepted; the CI rule is superseded by ADR 0066 | CI on every pull request | Saves time on a solo project | Medium: add CI earlier |
| ADR 0007 | The all-three scenarios (B10 to B21) are checked twice: against fakes in every task, and against the real stacks in `make smoke` before a release | Accepted | See the ADR | Many pass conditions can only be seen in Drizzle and Pour; fakes keep every task fast | Low |
| ADR 0008 | The issuer connection is checked every five minutes (configurable); a refusal or a missing `sub-accounts` scope marks it broken, a timeout leaves it as it was | Accepted | See the ADR | Card payments use a one-time token, so a revoked key would otherwise go unnoticed | Low |
| ADR 0009 | Foundry runs from a pinned image, as in Drizzle and Pour; `templ` is pinned in `./bin`. Amended by ADR 0020 (the version is v0.3.1020) | Accepted | Install Foundry locally; a `go tool` directive | Nothing installed globally; one Foundry version across the three repos | Low |
| ADR 0010 | Local ports on 127.0.0.1: Postgres 5433, Anvil 8546, HTTP 8081, each overridable; the three repos run side by side | Accepted | One shared Postgres; random host ports | The three stacks run side by side and each still runs alone | Low |
| ADR 0011 | A by-hand Base Sepolia smoke test (`make smoke-testnet`) with Circle's testnet USDC and faucet-funded test wallets | Accepted | Wait for Drizzle and Pour's demo milestone; run it in CI | Proves early that switching chains is configuration only | Low |
| ADR 0012 | Go libraries and tools pinned (pgx, sqlc, goose, Chi, oapi-codegen, testcontainers, rapid, golangci-lint, OpenTelemetry); tools installed into `./bin`. Amended by ADRs 0021 and 0022 | Accepted | `database/sql` with `lib/pq`; an ORM; golang-migrate; a full web framework; a second language for the runner | Same versions as Drizzle and Pour where shared, so the repos upgrade together | Low |
| ADR 0013 | `MockUSDC`: one hand-written file (ERC-20, 6 decimals, open mint, EIP-3009); `forge-std` as a test-only submodule; deployed once by a one-shot Compose service at a fixed address | Accepted | OpenZeppelin; Circle's FiatToken source; an Anvil genesis or state file; Soldeer | A hundred lines beat a second Solidity dependency | Low |
| ADR 0014 | Wallet keys in a software keystore (AES-256-GCM, key derived from `ALLOWANCE_MASTER_KEY` with HKDF per purpose) behind `Keystore` and `Signer`; `agent` keys stored as SHA-256; every stored idempotency reply is sealed | Accepted | Envelope keys per agent; a cloud key service; plain stored replies; a slow hash for agent keys | One master key and the standard library keep it small; the interfaces let an HSM replace it | Medium |
| ADR 0015 | Rules live in the gateway, and an issuer's limits are a second layer. Check-and-reserve is one transaction behind the agent row lock; declines are stored as `declined` purchases with rule and values and replay unchanged; a failed balance read writes nothing | Accepted | Unrecorded declines; funds read before the lock; a balance column; a savepoint; a failed balance read as a decline | An agent can never pass a limit however its payments interleave, and a decline can be explained later | High |
| ADR 0016 | The x402 v2 exact-scheme client is written here (`internal/x402`, `internal/wallet`): strict parsing of seller headers, the domain read from the token, nonce from the purchase ID, `validBefore` at most 60 seconds ahead | Accepted | A third-party x402 SDK; the nonce from the 16 UUID bytes; `validAfter` in the past | The protocol part is small and a strict hand-written parser suits untrusted headers | Medium |
| ADR 0017 | One small set of decline reasons, and what each result tells the agent to do: `pending` and `free` are result statuses, a failure with no row retries with the same request ID, and a stored terminal result is replayed | Accepted | A twelfth reason for pending; mapping by the seller's text; one table for everything | An agent can act on a reason, and no seller or node text can steer it | Low |
| ADR 0018 | Amounts, payees and the token come only from the seller's 402 offer and the owner's record; plain `http` only for hosts in `ALLOWANCE_SELLER_HTTP_HOSTS`; no redirects; the reconciler never resends; no private-address guard (a known limit). The `local` flag and the payee source are amended by ADR 0032 | Accepted | A `local` mode flag; implicit loopback; payee check before the reserve; a reconciler that resends; following redirects | One explicit switch for `http`, and a signed payment can only go where the agent's URL said | Medium |
| ADR 0019 | The official MCP Go SDK v1.9.0, stateless Streamable HTTP with JSON replies, the SDK's bearer middleware over `agents.Authenticate` on every request, `/mcp` outside `/v1`; typed tools with no amount, payee or address input | Accepted | `mark3labs/mcp-go` or a hand-written JSON-RPC handler; sessions or SSE streams; `/mcp` inside `/v1` | The official SDK tracks the protocol and checks input against the schema; stateless makes the per-call key check the only design | Low |
| ADR 0020 | Allowance ships an API, a CLI and plain pages: `internal/web` is a thin in-process client of the REST API; the session token lives in an HttpOnly, SameSite=Strict cookie; forms carry their own `Idempotency-Key`; a strict CSP; `templ` and htmx vendored. The combined dashboard lives in Drizzle and Pour | Accepted | Pages that call the services directly; a server-side session table; a hand-made CSRF token | One place for validation, scoping and idempotency | Low |
| ADR 0021 | REST API skeleton: OpenAPI 3.0.3 contract first; `oapi-codegen` with `models` and `chi-server`; error body `{reason, message}`; deny-by-default guard with two public routes; owner scope answers 404 alike for unknown, malformed and foreign IDs | Accepted | Move to Go 1.26 for the strict server; hand-written routing | Keeps Go 1.25.4 and the same pin as Shop3 and Drizzle | Low |
| ADR 0022 | The gateway runs its own migrations at start (goose as a library, embedded files, session lock) and exits if it cannot; one schema file holds every table at the first migration | Accepted | The goose CLI in a Compose step; a migration per task | A self-contained binary, and tests need no extra tool | Low |
| ADR 0023 | Owner sign-in: argon2id (19456 KiB, 2 passes, at most four hashes at once), HS256 tokens for 15 minutes, `ALLOWANCE_JWT_KEY` of 32 bytes or more; login failures look alike; emails are lowercase | Accepted | bcrypt; long-lived tokens or refresh; RS256 | Standard and easy to explain | Low |
| ADR 0024 | Idempotency keys on every mutating REST call (log-in exempt): scoped per owner, claimed in the request transaction, reply stored with the change, only 2xx stored, the same key with different bytes is `409` | Accepted | A separate claim transaction; an advisory lock; storing every status | The key can never be stored without its change, and a concurrent duplicate waits for the first | Medium |
| ADR 0025 | Scenarios are YAML files (`scenarios/`) of agents and steps, run by `internal/scenario` through `runner --brain=script` and by the end-to-end tests; the runner creates and funds its own agents; faults are injected with `docker compose pause` | Accepted | Tool calls only with the CLI creating the agent; a fault proxy; JSON files | One file is the whole scenario, so the test and the demo cannot differ | Low |
| ADR 0026 | Stored idempotency replies are kept 24 hours and swept hourly; a key reused after that is a new request. Amends ADR 0024 | Accepted | Keeping a claim with no reply; dropping key-bearing replies after the first read | A reply can hold an agent key, so it should not live for ever | Low |
| ADR 0027 | Search before writing a helper, and mark generated code: a second copy goes into a shared package with the differences as parameters | Accepted | See the ADR | One helper per job; generated code can be regenerated without merge conflicts | Low |
| ADR 0028 | The issuer interface reads the main balance and agent status, and syncs four rules: the per-purchase cap, the daily limit, freeze and expiry. Categories and sellers stay in the gateway | Accepted | Sync every rule | Every synced value maps one to one, and nothing in the sync can widen what the gateway allows | Medium |
| ADR 0029 | A retryable card decline does not hold the checkout session: the next call on the session makes a new attempt. Amended by ADR 0036 for an unclear completion | Accepted | See the ADR | A retry can succeed without a new session | Low |
| ADR 0030 | Checkout follows ACP 2026-04-17, as Shop3 built it | Accepted | See the ADR | Shop3 and the gateway agree on one protocol version | Medium |
| ADR 0031 | The combined setup builds the sibling repos from this repo's Compose. Amended by ADRs 0038 and 0044 | Accepted | See the ADR | One command brings up the combined stack from a fresh checkout | Low |
| ADR 0032 | The gateway reads a seller's `GET /v1/merchant` descriptor before the first call (cached for an hour); its category feeds the rules, its `pay_to` is the payee check when the owner has none on file, and a descriptor that offers `deliver_to` makes the gateway write the POST body itself; `ALLOWANCE_ENV` gates plain-http seller hosts | Accepted (picked on Denton's delegation, 2026-12-06) | Fail open on an unreadable descriptor; read it when the owner adds the host; cache for ever | The descriptor binds the payee and the delivery address, so a seller that has one is never paid on host alone | Medium |
| ADR 0033 | Shop3 joins the stack through `deploy/compose/compose.shop3.yml`, which extends Shop3's own services from `../shop3`; the end-to-end test that needs it has the build tag `shop3` and the target `make test-e2e-shop3` | Accepted | Shop3 in the base file; copy its services; skip the test when Shop3 is absent | The base stack still runs alone, and Shop3's settings are never copied here | Low |
| ADR 0034 | Issuer connections: the issuer URL comes from `ALLOWANCE_ISSUER_DRIZZLE_URL`, never from a request; the account is the one `/v1/me` returns, and only if it returns exactly one; one connection per owner and issuer; the secret is sealed; the issuer is checked before anything is written | Accepted (picked on Denton's delegation, 2026-12-06) | A `base_url` in the request body; take the first of several accounts | The gateway sends a client secret only to an address the operator chose | Medium |
| ADR 0035 | Onboarding sends a body that cannot change between attempts and then syncs the real rules, so a lost reply is repaired by repeating the request; the gateway commits a freeze, a rule change, a close or a disconnect first and the issuer is told after the commit; a link is in step when the issuer holds the agent's rules version and freeze state; card numbers are sealed under their own purpose | Accepted (picked on Denton's delegation, 2026-12-06) | The body from the current rules; calling the issuer inside the handler | A lost reply, a rule change in flight or an issuer outage can only make a card wait, never create a second agent | Medium |
| ADR 0036 | Card checkout: the dedupe key is derived from the session and attempt; the gateway walks the attempts; an unclear `complete` is retried once with the same key and token and never released (amends ADR 0029); the token is requested before the purchase is marked `paying`; a card goes only to a provider on `ALLOWANCE_PAYMENT_PROVIDERS` | Accepted (picked on Denton's delegation, 2026-12-06) | A `request_id` input; release on any 503; mark `paying` before the token; settle by a session read | Twenty concurrent calls on a session make one purchase and one order, and an unclear outcome can only leave a payment pending, never pay twice | High |
| ADR 0037 | The Drizzle adapter maps every answer to a sentinel with a fixed sentence, drops the cached token on any 401, never retries, and never sends Drizzle's merchant or MCC lists; a Drizzle-shaped fake runs in the `fake-issuer` container so the Compose gateway runs the real adapter. Amended by ADR 0047 for the names | Accepted (picked on Denton's delegation, 2026-12-06) | Scenarios in process with the fake injected; a fake mode in the gateway binary; smoke only | The gateway check runs the production adapter against a fake, and a reply body never reaches an error | Medium |
| ADR 0038 | `make smoke` runs Drizzle and Pour as its own Compose project through its own make and joins it to this stack by the external network `allowance-smoke`; amends ADR 0031 | Accepted (picked on Denton's delegation, 2026-12-06) | `extends` every Drizzle service; Compose `include`; reach Drizzle through the host | Drizzle runs exactly as its own repo runs it, and no Drizzle setting is copied here | Low |
| ADR 0039 | Agent loop speed: Docker once per stream, no minor-only fix cycles, opt-in task briefs (drizzle-and-pour ADR 0068) | Accepted | See the ADR | A faster build loop for agents, with the same checks | Low |
| ADR 0040 | Tasks without MCP sessions: one open task per agent, opened by the owner or by `start_task`; limits of 30 steps, 300 seconds and $0.50 by default | Accepted | See the ADR | MCP keeps no session, so the agent's key is the only handle a task can have | Medium |
| ADR 0041 | The activity log is insert-only by a trigger, redacted before insert, and live by a polled event stream | Accepted | `LISTEN/NOTIFY`, which pins one connection per open page | The owner can trust the log, and the stream pins no connection | Low |
| ADR 0042 | The LLM runner is a `Model` interface with one real provider, Anthropic's Messages API (`claude-sonnet-5-5`, $2 and $10 per million tokens), and a scripted fake; $0.50 per task, cost in integer micros from a price table; the key comes only from `ALLOWANCE_MODEL_API_KEY`; off in CI and outside `ALLOWANCE_ENV=local` | Accepted (Denton, 2026-12-06) | Two real providers; a provider-neutral library; raw HTTP | Typed tool-use blocks and errors, one small interface for later providers, and no key in any test | Medium |
| ADR 0043 | Every outbound client gets a transport that carries `traceparent`; each MCP tool call is a server span; export over OTLP/HTTP only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set; the chain RPC span carries no URL | Accepted | Waiting for Drizzle's settlement before building the card scenarios; a newer `otlptracehttp` line (needs Go 1.26) | The same trace ID can cross the gateway, Shop3 and Drizzle with no shared code | Low |
| ADR 0044 | The combined smoke runs two local chains: Drizzle's own Anvil, and this repo's Anvil for the agent wallets and Shop3's NFTs. Amends ADRs 0031 and 0038 | Accepted | See the ADR | Drizzle settles exactly as its own suites run it | Low |
| ADR 0045 | Withdrawals are owner-only, under the wallet lock, signed by the agent wallet and sent by a relayer that pays the gas; never an MCP tool | Accepted | See the ADR | The owner's money leaves the wallet on the owner's word, and the agent needs no gas | Medium |
| ADR 0046 | Refunds: once an hour the reconciler reads Shop3's `GET /v1/orders/{id}` for card purchases approved in the last 7 days; `refunded` moves the purchase and releases its reservation once; the gateway moves no money | Accepted | A callback from the shop (needs an inbound route the shop does not have) | A refund frees the daily limit exactly once, however often the shop is read | Low |
| ADR 0047 | The Drizzle adapter follows Drizzle's sub-account contract: `/v1/accounts/{id}/sub-accounts` and `/v1/sub-accounts/{id}`, the agent's ID as `reference`, and the `sub-accounts` scope; a pair made with the old scope shows `broken`; the owner-facing routes keep their shape. Supersedes the issuer-side names in ADRs 0034, 0035 and 0037 | Accepted (Denton, 2026-12-06) | A compatibility shim for the old routes | Drizzle keeps none, and the project is unreleased | Low |
| ADR 0048 | `get_budget` and the owner's pages read both balances through one `budget.Reader`; every chain read and the issuer read is bounded at 5 seconds, so a hung node gives `processor_unavailable` and a hung issuer gives `card.status: "unavailable"` | Accepted (picked on Denton's delegation, 2026-12-06) | The read inside `internal/mcp`; bounding inside `wallet.Chain` | The owner's page reuses the same read, and each caller bounds the context it already holds | Low |
| ADR 0049 | The task gate is one MCP SDK receiving middleware on `tools/call`, so calls the SDK refuses are counted too; a step is one conditional update; the agent's newest task decides each call; runners claim and report cost by agent key | Accepted (picked by the brief writer within ADR 0040, 2026-12-06) | A wrapper around each typed tool handler; read-then-write step counting | The SDK checks arguments inside the typed handler, so only middleware sees every call; a conditional update re-checks the limit after each lock wait | Medium |
| ADR 0050 | A hostile seller as extra paths on the sample seller, which serves its descriptor so the payee check runs; a secret scan reads exact known values and shapes, and a finding never holds the value | Accepted | See the ADR | The attacks are tested against a seller that attacks on purpose, and no finding repeats a secret | Low |
| ADR 0051 | The agent page: a `GET /v1/agents/{id}/balances` route over the one reader; a live log through a cookie-carried stream route read by a static `activity.js`; the page's own POST routes are capped at 64 KiB, and each form carries its own `Idempotency-Key` | Accepted (picked by the implementer within ADRs 0020, 0041 and 0048, 2026-12-06) | `web.Deps` holding the reader; a page-side `fetch` with a bearer; renewing the cookie on each stream connect | The pages stay a thin client of the API, and the `HttpOnly` cookie stays unreadable by script | Low |
| ADR 0052 | The pages take the shared design system: `tokens.css` and bundled fonts (OFL 1.1) in `internal/web/static`, a new stylesheet, server-rendered fragments for the interactions; the page policy gains only `font-src 'self'`. Amends ADRs 0020 and 0051 | Accepted (picked under Denton's request to apply the design handoff, 2026-12-06) | Extending the old stylesheet; inline styles with `unsafe-inline`; a client-side framework; a font CDN | One look across the three systems without loosening the page policy or adding a build step | Low |
| ADR 0053 | Hosted mode: one flag, `ALLOWANCE_HOSTED`, that fails closed; the model runner is off on a hosted gateway; visitors drive their agents with their own MCP clients; card money is simulated on the hosted Drizzle | Accepted (Denton, 2026-12-07; the card rail and the fail-closed rules picked by Claude under his delegation) | Real LLM agents on the hosted demo | No model key can reach a visitor's agent, and one missed check cannot give a hosted gateway a model key | Medium |
| ADR 0054 | Browser tests of the gateway's pages: `@playwright/test` 1.65.2 in `e2e/ui` against the running Compose stack; the browser is never installed by a script, and traces, video and screenshots are off, so the agent key shown once never reaches a file | Accepted (picked by Claude, approved by Denton, 2026-12-07) | A root `package.json`; traces or screenshots on failure; installing the browser from the test script | The pages are checked in a real browser without Node tooling in the Go root, and the key never reaches disk | Low |
| ADR 0055 | Testnet faucet pool: one capped grant of testnet USDC per new agent, from a pool, hosted only; sent by the reconciler through the withdrawal relayer and settled by `authorizationState` | Accepted | See the ADR | A new agent has money to try without real funds, and the daily count bounds the loss | Low |
| ADR 0056 | Rate limits: per client address on sign-up and per agent on agent calls, kept in the gateway process; bounded map of 10,000 keys. The log-in part is superseded in part by ADR 0063 | Accepted | See the ADR | Bounded cost and abuse on a public gateway | Low |
| ADR 0057 | The card's last four digits come from the agent's own issuer link; the card number is never read | Accepted | Read the digits from the issuer | The gateway already stores the four digits; the number stays sealed | Low |
| ADR 0058 | Batched balances on the agents list (`?include=balances`), and today's split of the day's reservations by source with the declined count | Accepted | See the ADR | One query gives the day's card, wallet and declined totals, equal to the daily counter | Low |
| ADR 0059 | The hosted deploy is one Kustomize base, `deploy/k8s/allowance`: its own Postgres, the gateway at one replica with `Recreate`, a ConfigMap, a Traefik Ingress on a placeholder host; no Secret object in the base; one image cross-compiled for amd64 and arm64 | Accepted (picked by Claude on Denton's delegation, 2026-12-07) | One Postgres for the three apps; Helm; a Secret manifest in the base | Each app keeps its own data and reset; the relayer nonce and the limiters stay in one process | Medium |
| ADR 0060 | The nightly demo reset sweeps each agent wallet to the faucet pool, then drops and recreates the schema and migrates; it refuses before connecting unless `ALLOWANCE_RESET_CONFIRM` is the target database's name, and while the gateway answers `/readyz`; the CronJob runs at 03:00 UTC | Accepted (picked by Claude on Denton's delegation, 2026-12-07) | Deleting rows (the activity trigger refuses); archiving, then deleting | The insert-only log is never weakened; the loss per night is bounded by the daily grant cap; who scales the gateway to zero is still open | Medium |
| ADR 0061 | k3d is the local cluster for manifest checks (cluster `allowance`, context `k3d-allowance`); `kubectl` runs only with a `k3d-*` context | Accepted (picked by Claude on Denton's delegation, 2026-12-07) | kind; Docker Desktop's cluster | Same distribution as the hosted VM, and a context name that marks a local cluster | Low |
| ADR 0062 | The hosted gateway uses Base Sepolia's public RPC, `https://sepolia.base.org`, in the ConfigMap | Accepted (picked by Claude on Denton's delegation, 2026-12-07) | A paid provider with a key | No key, so no secret and no spend; a rate-limited demo is a new ADR | Low |
| ADR 0063 | Log-in is limited per client address and, in a separate limiter, per normalized email (`ALLOWANCE_LOGIN_PER_HOUR`, default 20); the same refusal for known and unknown emails; supersedes ADR 0056's "log-in is not limited here" | Accepted (picked by Claude on Denton's delegation, 2026-12-07) | Sharing the sign-up bucket; limiting on the web `/login` page | Log-in hashes with argon2id on a public gateway, so a shared bucket would let log-in spend sign-up allowance | Low |
| ADR 0064 | The nightly hosted demo is the CronJob `allowance-demo` (03:10 UTC, `Forbid`, the script brain, no model key and no Secret) running `scenarios/demo-hosted.yaml`: a new agent waits for its faucet grant and reads its budget, with no payment | Accepted (picked by Claude on Denton's delegation, 2026-12-07) | Running `demo.yaml` as it is (its plain-http seller is refused in production); a sample seller in the cluster | The cluster has no https seller to pay, and a Job that fails on a healthy gateway says nothing | Low |
| ADR 0065 | Acceptance scenario IDs are local to the repository: this repo owns B4 to B21, Shop3 has its own B4 and B5, and outside the repo a scenario is cited as "Allowance B4"; amends ADR 0005 | Accepted (picked by Claude under Denton's delegation, 2026-12-07) | Have Shop3 rename its B4 and B5 (pinned by a test there and cited in its demo script) | Matches how ADR numbers and P IDs already work | Low |
| ADR 0066 | CI: the fast job (`check-gen`, `lint`, `test`) runs on pull requests into `dev` and `main`; the Docker jobs (`integration`, `e2e`) run on pull requests into `main` and on `workflow_dispatch`; supersedes ADR 0006's CI rule | Accepted (picked by Claude on Denton's delegation, confirmed 2026-12-07) | Everything on every pull request; keep ADR 0006 | A break is caught in minutes at no Docker cost, and the Docker pass stays once per stream and once per release | Low |
| ADR 0067 | Pay requests are fingerprinted: an HMAC over method, URL and the agent's body, stored on the purchase; a reused request ID with another fingerprint is refused with `ErrRequestIDReused`, a tool error with no row and nothing sent; rows without a hash replay as before; amends ADR 0018's known limit | Accepted (picked by Claude on Denton's delegation, confirmed 2026-12-07) | A new decline reason; returning the stored result | A reused ID is a caller mistake, not a payment outcome, and a different request must not get another request's result | Low |
| ADR 0068 | Settlement stores the seller's reply on the row before settling, keeps the wait to the end of the signed window for a refusal with an unspent authorization, and names the refusal in the expired row's message | Accepted (picked by Claude on Denton's delegation, confirmed 2026-12-07) | Releasing early; a second settlement path | An early release could leave a later spend unrecorded; the defect was the hidden refusal and the lost reply | Low |
| ADR 0069 | The activity stream starts each poll two seconds before the cursor's uuidv7 time and skips rows already sent; amends ADR 0041 | Accepted (picked by Claude on Denton's delegation, confirmed 2026-12-07) | A commit-order sequence; an advisory lock on writers; snapshot reads | A sequence is not commit order, a lock serializes every write, and short transactions fit in two seconds | Low |
| ADR 0070 | An issuer link is committed as `pending` before the issuer call and set `active` in the final transaction; a gateway recovery job finishes pending links; readers never see a `pending` link; amends ADR 0035 | Accepted (picked by Claude on Denton's delegation, confirmed 2026-12-07) | A compensating delete; accept and document | A delete cannot run after a crash, and a leftover issuer agent holds owner money | Medium: changes the link table and every link reader |
| ADR 0071 | `GET /v1/agents/{id}` sends an `ETag` over the allowed-seller list and `PATCH` takes an optional `If-Match` on it (412 on mismatch, checked under the row lock); `allowancectl allow-seller` retries once | Accepted (picked by Claude on Denton's delegation, confirmed 2026-12-07) | An add-seller endpoint; a version over the whole rules row | No new route, existing clients unchanged, and a lost seller edit is refused | Low |
| ADR 0074 | One checkout profile per owner (`owner_profiles`, `GET`/`PUT /v1/profile`, a Profile page); `pay_checkout` answers `profile_incomplete` (a twelfth reason, not retryable) before any session read, card or token, and sends the profile as ACP `buyer` and `fulfillment_details.address` after the reservation, keyed by the purchase ID, then re-reads the session; `get_budget` shows only `on_file` and `ships_to`; amends ADR 0017 | Accepted (picked by Claude on Denton's delegation, 2026-12-09) | Detecting goods per session; sending before the reservation; a key from the attempt; a per-agent profile; encryption at rest | Personal data reaches only an allowed shop for a reserved purchase, and the model never sees or sends an address | Medium: changes the card checkout order and adds a table |
| ADR 0076 | The pages are restyled on hand-edited Allowance tokens: flat solid panels with a 1 px edge and no header band or icon chip, muted text at about 9:1 (`#a8afc0`), one 40 px control height and radius, KPI strips on the Agents and agent pages (only Spent today splits by rail), an "i" on Left to spend today, and a read-only `GET /wallets` page; amends ADR 0052 | Accepted (picked by Claude on Denton's delegation, 2026-12-09) | Re-copying `tokens.json`; the prototype's muted colour; building the prototype's script-driven extras and Fund or Withdraw | One panel style and readable muted text, with no new route that changes anything | Low: styles and markup only, plus one read-only page |
| Brains | Three interchangeable agent brains (LLM, scripted, outside MCP client) behind one task contract | Decided | One fixed brain | Lets tests be deterministic and demos use real models | Low |
| Wallet and card | Every agent has its own USDC wallet; an issuer adds a card; the seller decides which one pays; `get_budget` shows both | Decided | Card only; wallet only | Shows both payment paths | High |
| Accounts | Separate owner accounts, linked to Drizzle by an API client ID and secret; tenancy by owner | Decided | A shared login with Drizzle | A gateway never holds the owner's password at the issuer | High |
| Agent key | The `alw_` agent key is the bearer token itself (stored as a SHA-256 hash), with no token exchange | Accepted (ADR 0014) | A JWT exchange for agents | Fewer moving parts | Medium |
| x402 client | x402 v2, exact scheme, client written in this repo | Decided 2026-12-04 (ADR 0016) | A third-party x402 library | The protocol is small and the SDKs keep changing | Medium |
| Language | Go for the services, the tools and the runners, behind one `Model` interface (ADR 0042). Two exceptions: Solidity for the mock token (ADR 0013), and TypeScript for the browser tests (ADR 0054) | Accepted (ADR 0012) | A second language for the runner | One toolchain for the services, and the agents debug one language | Medium |
| Delivery address | The gateway hard-codes where an NFT goes: the owner's delivery address, else the agent's wallet | Decided 2026-12-04 | Let the model choose | A prompt injection cannot redirect goods | Low |
| Card custody | The gateway holds the card, sealed, and swaps it for a one-time token at the provider | Accepted (ADRs 0035 and 0036) | The agent holds the card | The agent's model never sees card data | High |
| Source of truth for price and payee | Amounts and payees come from the seller's record, not from the model | Accepted (ADR 0018) | Trust the model's numbers | Prompt-injection defence | Medium |
| Two layers of rules | Rules live in the gateway; the issuer's limits are a second layer | Accepted (ADR 0015) | Rules in one place only | Defence in depth, but the two can drift (see section 6) | Medium |
| Decline reasons | A fixed set of reasons, each with a retry flag | Accepted (ADRs 0015 and 0017) | Raw issuer codes | An agent can act on a reason | Low |
| Seller support | The pay tools work with any seller that follows the protocol | Accepted (ADR 0018) | Shop3 only | Shows the gateway is general | Low |
| Wallet key | A software keystore first (AES-256-GCM behind `Keystore` and `Signer` interfaces), a smart account later | Accepted (ADR 0014) | A smart account with an on-chain cap now | Fast to build; the interface keeps the upgrade open | Medium |
| Surfaces | Allowance ships an API, a CLI and plain pages; the combined dashboard lives in Drizzle and Pour | Accepted (ADR 0020) | A full dashboard here | Keeps this repo small | Low |
| Agent credential in Drizzle | None per agent: the owner's API client acts for the gateway, and each agent is a sub-account | Accepted (ADRs 0034 and 0047) | One key per agent | One secret per owner | Medium |
| Drizzle connection | One connection per owner and issuer; linking again replaces the pair | Accepted (ADR 0034) | One per agent | Simpler to link and revoke | Medium |
| Money | `int64` micros, no floats; decimal strings in JSON; UUID IDs | Decided | Floats; integer cents | Exact arithmetic with room for sub-cent prices | High |
| Check and reserve | One Postgres transaction per purchase (row lock plus conditional update on the day's usage) | Decided (ADR 0015) | Read the limit, then spend | Closes the race between check and spend | High |
| Retry safety | Deterministic payment nonce from the purchase ID; the purchase ID is the idempotency key to the shop | Decided (ADR 0018) | A random nonce | A retry cannot pay twice | High |
| Daily limit | Counted across both sources (wallet and card) | Decided (ADR 0015) | Separate limits per source | One budget per agent | Medium |
| Task limits | 30 steps, 5 minutes and a cost cap per task, the owner may lower them | Decided (ADR 0040) | No limits | Stops runaway agents | Low |
| Owner login | argon2id passwords and a 15-minute JWT | Accepted (ADR 0023) | bcrypt; long-lived tokens | Standard, easy to explain | Low |
| Reconciler | A 30-second reconciler finishes stuck purchases, withdrawals and grants | Decided (ADRs 0018, 0045 and 0055) | Manual repair only | Crash safety | Low |

### Decisions made in drizzle-and-pour that this repo depends on

Settled in drizzle-and-pour on 2026-12-04:
- Drizzle builds the agent funding postings in its ledger, and its agent hooks, as part of its second milestone. Allowance's card path depends on them.
- Drizzle's account service gets a minimal real create, freeze and close agent path first; API clients and the rest follow.
- Drizzle's authorization checks the daily limit in its own policy service, and checks funds atomically in the ledger when it places the hold.

## 4. How a decision is recorded here

1. A choice with more than one reasonable option is written up with its options and their trade-offs before it is built.
2. Once settled, the decision is an ADR in `docs/adr/NNNN-title.md` with status `accepted`: context, options considered, decision and consequences. Its row goes in section 3.
3. A recorded decision is never edited to change its meaning. A new ADR supersedes it, and the old row names the new one.
4. A change to a component, a flow or a boundary updates sections 1 and 2 in the same change.

## 5. Open questions

- When the wallet becomes a smart account with an on-chain spending cap.
- How a wallet is funded from Drizzle, which needs a withdrawal feature in Drizzle.
- An OAuth connect flow instead of a pasted client ID and secret (planned later).
- Whether a card-only agent can be created directly from Drizzle's dashboard.
- Who scales the hosted gateway to zero for the nightly reset (ADR 0060): RBAC for a kubectl job, RBAC for `resetdemo` to call the API, or a reset by hand. Until one is chosen, the CronJob refuses while the gateway is up.
- Whether to rename the `gateway` and `runner` binaries, and the name of the agent event topic.

## 6. Risks

- Three repos compete for time with the Drizzle core.
- Rules held in two places (the gateway and the issuer) can drift. The sync covers four rules, and a link not in step blocks card payments.
- A prompt injection finds a path no rule covers. Seller text is treated as data, and the tools take no amount, payee or address.
- Wallet keys in the software keystore could leak. Testnet money only.
- Card numbers held by the gateway look like bad practice. The numbers are synthetic, and they stay sealed.
- Seller URLs have no private-address guard (ADR 0018), so a seller could point the gateway at an internal address.
- Rate limits and the reconciler run in one process. A second gateway replica would split the limits and needs a design first (ADR 0056).
- x402 and MCP SDKs keep changing.
- The design spec is private (ADR 0002), so the public docs can drift from it. The git hooks are local only (ADR 0003).

## 7. Glossary

The full list is in [GLOSSARY.md](GLOSSARY.md). The terms the architecture uses most:

- **x402:** a way to pay over HTTP. The seller replies `402 Payment Required` with a price; the buyer signs a payment and retries.
- **EIP-3009:** a USDC feature that lets a holder sign a transfer that someone else submits, so the signer needs no gas.
- **MCP:** Model Context Protocol, how an AI agent discovers and calls tools.
- **Idempotency key:** a label on a request so that sending it twice has the effect of sending it once.
- **Reconciler:** a background job that finds half-finished work and completes or undoes it.
- **Sub-account:** a ledger account under an owner's issuer account that holds one agent's money and card.
- **Purchase and reservation:** a purchase is one payment attempt; its reservation is the amount held against the agent's limits until the purchase is committed or released.
- **Seller descriptor:** the `GET /v1/merchant` answer a seller gives, which names its category, its payee and whether it delivers to a buyer-chosen address.
- **Foundry:** the Solidity toolkit: `forge test` runs contract tests, `anvil` runs a local chain.
- **Base Sepolia:** Base's public test network (chain 84532), where USDC comes free from Circle's faucet.

## 8. Changelog

| Date | Change |
| --- | --- |
| 2026-12-04 | File created from the ADRs and the ecosystem review. |
| 2026-12-04 to 2026-12-05 | Foundation: governance, the build and runtime pins, the schema, owner sign-in, the agent routes, the keystore, the rules and check-and-reserve, the x402 client, the pay flow, the MCP server, the scripted runner, the owner CLI and the pages (ADRs 0009 to 0026). |
| 2026-12-06 | Seller descriptor and Shop3 override (ADRs 0032 and 0033); issuer connections, onboarding, card checkout, the Drizzle adapter and its fake (ADRs 0034 to 0038, 0047); tasks, the activity log, the LLM runner, the outside client and the hostile seller (ADRs 0040 to 0042, 0049, 0050); trace context, the two-chain smoke, withdrawals and refunds (ADRs 0043 to 0046); two balances, the agent page's balances and stream, the design system (ADRs 0048, 0051, 0052). |
| 2026-12-07 | Hosted mode, the testnet faucet, rate limits, batched balances, card last four, Playwright page tests (ADRs 0053 to 0058, 0054). The hosted deploy, the log-in limits, the nightly reset and the hosted demo (ADRs 0059 to 0064). |
| 2026-12-07 | Documentation refresh: the README rewritten with a summary, diagrams for the card and x402 payment flows, and the current settings and routes; this file brought in line with the code, with every ADR in the decision log; open questions and risks updated. |
| 2026-12-07 | Acceptance scenario IDs are local to the repository (ADR 0065). |
| 2026-12-08 | Sprint 6 decisions (ADRs 0066 to 0071): CI on `dev`, pay request fingerprint, settlement, live log window, link intent, rule precondition. |
