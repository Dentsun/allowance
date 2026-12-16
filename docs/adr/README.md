# Architecture decisions

Read this index first, then open only the ADRs your work depends on. Every ADR here is accepted. Numbers are local to this repo: drizzle-and-pour and shop3 have their own ADRs with the same numbers and different meanings, so cite as "allowance ADR 0010" outside this repo. The decision log and the architecture are in [`DECISIONS_AND_ARCHITECTURE.md`](../../DECISIONS_AND_ARCHITECTURE.md).

Some ADRs name working files that are not in this repository: the design spec, `docs/plan.md`, `docs/deps.md`, `docs/environment.md`, `docs/decisions-pending.md` and `CLAUDE.md`. They are local files (ADRs 0002 and 0003), and each ADR stands without them.

## Repo and project rules

- 0001 Apache-2.0 licence
- 0002 The design spec stays private
- 0003 Git hooks and agent setup stay local
- 0004 Public repository, governance files first
- 0005 Acceptance scenario and safety property IDs are public (amended by 0065)
- 0065 Acceptance scenario IDs are local to the repository
- 0006 CI runs only on release pull requests (superseded in part by 0066)
- 0066 CI: the fast job runs on pull requests into dev, the Docker jobs on main and by hand
- 0027 Search before writing a helper, and mark generated code
- 0039 Agent loop speed: Docker once per stream, no minor-only fix cycles, opt-in task briefs (drizzle ADR 0068)
- 0077 The README is a product page; the reference moves to `docs/reference.md` and `docs/development.md`

## Build, services and contracts

- 0007 The all-three scenarios are checked twice: against fakes in every task, for real before a release
- 0008 The issuer connection is checked every five minutes
- 0009 Foundry runs from a pinned image; templ is pinned in `./bin`
- 0010 Local ports that do not collide with the other two repos
- 0031 The combined setup builds the sibling repos from this repo's Compose
- 0033 Shop3 joins the stack through a Compose override, and its end-to-end test has its own build tag

## Runtime behaviour

- 0032 The gateway reads a seller's descriptor before the first call, and plain-http sellers work only in a local environment
- 0034 Issuer connections: the issuer URL comes from configuration, and the route is scoped by name

## Payments, keys and the API
- 0011 A by-hand Base Sepolia smoke test
- 0012 Go libraries and tools, pinned
- 0013 MockUSDC, forge-std and the deploy step
- 0014 Wallet keys, agent keys and sealed replies (amended by 0084: three custody kinds; by 0099: the key reference is optional)
- 0015 Rules live in the gateway; an issuer's limits are a second layer
- 0016 The x402 v2 exact-scheme client is written here
- 0017 One small set of decline reasons, and what each result tells the agent to do (amended by 0074: a twelfth reason; by 0082: three confirmation reasons)
- 0018 Amounts, payees and the token come from the seller's offer and the owner's record, never the tool input (amended by 0067 and 0068; its open note on private addresses is closed by 0098)
- 0019 The agent tools are served by the official MCP Go SDK over stateless Streamable HTTP, one agent key per request
- 0020 Allowance ships an API, a CLI and plain pages (templ, htmx); the combined dashboard lives in Drizzle and Pour
- 0021 REST API skeleton and the generator runtime pin
- 0022 Migrations run by the gateway at start
- 0023 Owner sign-in: argon2id and HS256 tokens
- 0024 Idempotency keys
- 0025 Scenarios are YAML files run by a scripted MCP client that provisions its own agents and injects faults
- 0026 Stored idempotency replies are kept 24 hours, then swept
- 0067 Pay requests are fingerprinted: a reused request ID with a different request is refused
- 0068 Settlement keeps its safety wait, stores the seller's reply first and reports a refusal
- 0071 Rule edits carry an optional precondition (ETag and If-Match) on the allowed-seller list

## Card checkout and the issuer

- 0028 The issuer interface reads the main balance and agent status, and syncs only four rules
- 0029 A retryable card decline does not hold the checkout session
- 0030 Checkout follows ACP 2026-04-17, as Shop3 built it
- 0035 Onboarding sends a body that cannot change, the real rules follow, and the gateway acts before the issuer (link row amended by 0070)
- 0036 Card checkout: one open purchase per session, tied to it by the purchase key (amends 0029 for an unclear complete; amended by 0095)
- 0037 The Drizzle adapter, a Drizzle-shaped fake server for the gateway check, and three issuer-suite adjustments
- 0038 make smoke runs Drizzle and Pour as its own Compose project, joined by one network (amends 0031)
- 0070 An issuer link is written as an intent first, and a recovery job finishes it (amends 0035; amended by 0092)
- 0074 The owner's checkout profile, sent to the shop by the gateway after the reservation (amends 0017)
- 0095 A checkout call refused before it reserves looks for the session's purchase again (amends 0036)

## Tasks, the log, refunds and withdrawals

- 0040 Tasks without MCP sessions: one open task per agent, opened by the owner or by `start_task`
- 0041 The activity log: insert-only by a trigger, redacted before insert, live by a polled event stream (live stream amended by 0069)
- 0042 The LLM runner: a `Model` interface, Anthropic as the first provider, a fake for tests, a $0.50 cap per task (amended by 0089: any model; by 0104: the runner waits for a confirmation)
- 0043 Trace context on every outbound client, export off by default, and B14 built before Drizzle's settlement
- 0044 The combined smoke runs two local chains (amends 0031 and 0038)
- 0045 Withdrawals: owner-only, under the wallet lock, signed by the agent wallet and sent by a relayer
- 0046 Refunds: the reconciler reads the shop's order hourly and releases the reservation once
- 0047 The Drizzle adapter follows Drizzle's sub-account contract (drizzle ADR 0077)
- 0048 Two balances: one shared read, and every chain or issuer read bounded at 5 seconds
- 0049 The task gate is one SDK middleware with a conditional step; runners claim and report cost by agent key (amended by 0091: a `purchase` activity kind; by 0104: a purchase read for runners)
- 0050 A hostile seller as paths on the sample seller, and a secret scan over tool results, activity rows and logs
- 0051 The agent page: a balances route, a cookie-carried live stream and a form-size cap on its own routes
- 0052 The design system: shared tokens and bundled fonts, a new stylesheet, server-rendered fragments for the interactions (amends 0020 and 0051; amended by 0076: flat panels without header bands or icon chips, the Allowance tokens edited by hand)
- 0069 The activity stream re-reads a trailing two-second window (amends 0041)
- 0072 The rail reads the owner email through the request context, once per page render
- 0073 The task row shows Spent and Model cost, each with an "i": a grouped query and a `spent` list per currency
- 0075 The "Run this agent" panel: the owner's own Claude as the runner, with copyable commands and no key (replaces 0053's hosted-only section)
- 0076 Restyle: flat panels, KPI strips on the Agents and agent pages, one control height, and a read-only Wallets page (amends 0052)

## Hosted mode, the faucet and the page tests

- 0053 Hosted mode: one flag that fails closed, the model runner off, visitors bring their own MCP client
- 0054 Playwright UI tests in `e2e/ui`, run against the running stack
- 0055 Testnet faucet pool: one capped grant per new agent, hosted only
- 0056 Rate limits: per client address on sign-up, per agent on agent calls
- 0057 Card last four from the agent's own issuer link
- 0058 Batched balances on the agents list, and today's split from reservations

## The hosted deploy and the demo

- 0059 Hosted deploy shape: one Kustomize base, own Postgres, one gateway replica, no Secret object in the base
- 0060 Nightly demo reset: sweep the wallets to the pool, then drop and rebuild the schema; confirmed by database name, refused while the gateway answers
- 0061 k3d for manifest checks: kubectl only on a `k3d-*` context, the guard hook unchanged
- 0062 Public testnet RPC: Base Sepolia's keyless endpoint in the ConfigMap
- 0063 Log-in limits: per client address and per email, the same refusal for known and unknown emails (supersedes 0056 in part)
- 0064 Hosted demo script: the nightly run shows the faucet grant and pays no seller, since the cluster has no https seller

## The open tool

- 0078 Allowance is a tool people run themselves; anything hosted is a testnet demo
- 0079 x402 is the headline flow, card checkout is the second, and no browser flow is built yet
- 0080 An agent connects in two ways, and the gateway never handles a subscription login
- 0081 One service with three surfaces: MCP, a REST API and events out
- 0082 Confirmation: a rule can ask the owner, and the purchase waits for the answer (amends 0017)
- 0083 Events go out as signed webhooks, written in the same transaction as the change (adds to 0041)
- 0084 A wallet's key is held by the gateway, the owner or a provider (amends 0014; amended by 0100: what the owner signs and for how long)
- 0085 Coinbase CDP is the first custody provider (added to by 0102)
- 0086 Drizzle is one optional card source in the main codebase, not a branch (adds to 0034 and 0037)
- 0087 Real money needs an explicit switch
- 0088 A first run needs only Docker, and PostgreSQL stays
- 0089 The built-in runner works with any model (amends 0042; added to by 0103)
- 0090 How a confirmation works: the owner's confirm pays in the background, and the database refuses an unconfirmed payment (adds to 0082; amended by 0094, 0096 and 0100)
- 0091 How webhooks are delivered: a leased outbox, a guarded client and a signed body (amends 0083, 0049 and, for the webhook client, 0043; amended by 0093, 0097, 0098 and 0105)
- 0092 Agent locks are `for no key update`, so writing a row that points at an agent never waits on them (amends 0070)
- 0093 Webhook delivery: the next attempt time is the lease, and only scheduled events hold up later ones (amends 0091)
- 0094 Confirmation details from the build: the reconciler rejects a closed agent's waits, and a resumed card purchase checks the session before the profile (amends 0090)
- 0096 A payment starts only for an active agent: the statement that moves a purchase to paying checks the agent (amends 0090)
- 0097 Events carry a database sequence number: delivery orders by it, and past events are read by it (amends 0091 and 0093)
- 0098 A seller the agent names cannot be an internal address, outside local mode (closes the note in 0018; amends 0091)
- 0099 The custody kind is a field of the agent, fixed when the agent is created (adds to 0084; amends 0014)
- 0100 An owner-held wallet signs at the confirm, with an expiry the signer sets, at most five minutes ahead (amends 0084 and 0090)
- 0101 The pages sign with the browser's wallet through a small script of our own (adds to 0084 and 0020)
- 0102 A provider-held agent gets its own account at the provider when it is created (adds to 0085)
- 0103 The second model adapter speaks Chat Completions, and the operator sets the provider, the address and the price (adds to 0089)
- 0104 The built-in runner waits for a confirmation itself, through a read that costs no step (adds to 0082 and 0049; amends 0042)
- 0105 The pages read waiting purchases by status, and the webhook is set on the Connections page (amends 0091)

## Adding one

Take the next free number, copy the shape of the nearest existing ADR (context, options considered, decision, consequences), and add a line to the matching group above in the same change.
