# Development and hosting

Running the stack, the checks, the hosted demo and its Kubernetes base. For what Allowance is and the quick start, see the [README](../README.md). For the API, the tools and the settings, see [`reference.md`](reference.md).

## The local stack

Contributors work with `make`, which needs Go 1.25.4, Docker, `make` and `bash`. The README's quick start (`docker compose run --rm --build quickstart`) needs only Docker: it runs the same stack from the root `compose.yaml`, which includes `deploy/compose/compose.yml`.

```bash
make tools   # once: sqlc, goose, oapi-codegen, templ and golangci-lint into ./bin
make up      # Postgres, Anvil with the mock USDC deployed, the gateway and the sample seller, all waited on
make demo    # make up, then scenario B4: an agent pays the seller three times and is declined on the fourth
make down    # stop everything and delete the database volume
```

`make demo` needs only Go and Docker: the generated page code is committed, so `make tools` and `make gen` are not needed first. It leaves the stack up.

| Service | URL or address (127.0.0.1 only) |
| --- | --- |
| Gateway | `http://127.0.0.1:8081` (`/healthz`, `/readyz`; the pages at `/signup`, `/login`, `/agents` and `/wallets`, and `/connections` unless the gateway is hosted with no issuer, and `/profile` when a card issuer is configured) |
| Postgres | `127.0.0.1:5433`, user, password and database `allowance` |
| Anvil (local chain) | `http://127.0.0.1:8546`, chain 31337 |
| Sample x402 seller | `http://seller:8080/nft/{id}` on the Compose network only (no host port); 1.50 USDC per NFT, see [`examples/seller`](../examples/seller/main.go) |
| Mock USDC (6 decimals, open mint, EIP-3009) | `0x5FbDB2315678afecb367f032d93F642f64180aa3` on Anvil, deployed by `make up`; see [`contracts/`](../contracts/README.md) |

Ports and the other settings can be overridden through [`env.example`](../env.example).

## Checks

Run these locally before a pull request. CI runs the fast job on pull requests into `dev` and `main` and the Docker jobs on `main` or by hand (ADR 0066).

- `make lint` and `make test`: the unit tests, with no Docker.
- `make test-contracts`: the Solidity tests for the mock token, in a Docker image.
- `make test-int`: the integration tests (run after `make test-contracts`; they start Postgres in a container).
- `make test-e2e`: the end-to-end suite against the stack from `make up` with the custody override (`deploy/compose/compose.custody.yml`: the gateway's CDP settings and a fake CDP on the sample seller, which B28 needs; it adds no service, so a plain `make down` afterwards removes everything). `make test-e2e E2E_RUN='TestB27_|TestB28_|TestCustody_'` runs only the tests that pattern matches. To run them by hand, `make up COMPOSE_EXTRA=deploy/compose/compose.custody.yml` with `ALLOWANCE_CONFIRM_SECONDS=60`, then `go test -tags e2e -count=1 -run '...' ./test/e2e/...`; a plain `make up` stack has no provider custody and fails B28.
- `make test-e2e-shop3`: the card scenarios (B10 to B21) and the Shop3 NFT scenario, against Shop3 and a fake issuer that the gateway reaches through its real Drizzle adapter. Afterwards: `make down COMPOSE_EXTRA="deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml"`. Shop3 comes from `../shop3` (or `SHOP3_DIR`); from a git worktree, give an absolute path.
- `make test-e2e-hosted`: the hosted rehearsal (see [Hosted demo](#hosted-demo)). Afterwards: `make down COMPOSE_EXTRA=deploy/compose/compose.hosted.yml`.
- `make test-ui`: the browser tests of the pages, after `make up`. A spec tagged `@no-issuer` needs a gateway with no card issuer (the plain stack); `@issuer` and `@fake-issuer` need one that offers an issuer, so on the plain stack run `make test-ui UI_ARGS="--grep-invert '@issuer|@fake-issuer'"`. A spec tagged `@webhooks` needs a gateway that is not hosted, which is every Compose stack here except the hosted rehearsal. To run the webhook spec and the page policy on the plain stack: `make test-ui UI_ARGS="connections-webhook.spec.ts connections.spec.ts csp.spec.ts --grep-invert '@issuer|@fake-issuer'"`. `make test-ui-headed` opens the browser.

### Browser tests of the pages

[`e2e/ui`](../e2e/ui) holds Playwright specs for the sign-up, log-in, agents, agent, wallets and connections pages (the webhook form too), and for the page policy: each page loads with no console error and no Content-Security-Policy violation (ADR 0054). `sign-confirm.spec.ts` checks Sign and confirm for an owner-held wallet (ADR 0101): it injects a stand-in `window.ethereum` whose signature comes from the Go command `internal/chaintest/ownersign/standin`, which the spec builds once per worker with `go build` (so it needs Go), and which also makes the throwaway key, funds it on the stack's Anvil (`ALLOWANCE_ANVIL_URL`, default `http://127.0.0.1:8546`) and has the agent pay the sample seller. Each test is a client of the running stack. It signs up a new owner with a random email, so tests share nothing.

- Needs Node 22 or newer and the Chromium build for Playwright 1.65.2 on the machine. Nothing here installs the browser. Install the pinned package once with `npm ci --prefix e2e/ui`.
- `ALLOWANCE_UI_URL` points the suite at another gateway (default `http://127.0.0.1:8081`).
- Traces, video and screenshots are off, because the agent key is shown once on a page and a recording would keep it.
- `npx --prefix e2e/ui playwright test --config e2e/ui/playwright.config.ts --list` lists the specs without a browser.

### The full check against Drizzle and Shop3

Before a release, by hand (ADRs 0006, 0007, 0038 and 0044): `make smoke` runs the issuer suite and the card scenarios B10 to B21 against the real stacks. Those are Drizzle and Pour's own services, with its Anvil, its `MockUSDC`, its trace store and its network simulator, started from `DRIZZLE_DIR` (default `../drizzle-and-pour`), and Shop3 on the same network simulator, from `SHOP3_DIR` (default `../shop3`). This gateway and its own Anvil run beside them, and the two chains stay separate. The three projects join on the Docker network `allowance-smoke`, and B18 reads the trace back from Drizzle's Tempo (`ALLOWANCE_TEMPO_URL`, default `http://127.0.0.1:3200`). From a git worktree, set both paths as absolute paths: `make smoke DRIZZLE_DIR=/path/to/drizzle-and-pour SHOP3_DIR=/path/to/shop3`.

`make smoke` refuses to start while a Drizzle and Pour database volume exists, since one left by another checkout keeps that checkout's migrations. `make smoke-down`, with the same two paths, removes both stacks, their volumes and the network. Do not run it beside another Drizzle and Pour stack: they share a project name and host ports. The stacks need about 10 GiB of memory in total.

### Testnet by hand

`make smoke-testnet` runs the gateway on Base Sepolia (chain 84532) with Circle's testnet USDC, and an agent buys one NFT from Shop3's Base Sepolia deployment (ADR 0011). It is never run in CI or by `make test-e2e`.

1. Export, from a git-ignored file, the variables in the testnet block of [`env.example`](../env.example): `ALLOWANCE_CHAIN_RPC_URL`, `ALLOWANCE_CHAIN_ID=84532`, `ALLOWANCE_TOKEN_ADDRESS`, and for withdrawals `ALLOWANCE_RELAYER_KEY` (a fresh key funded with testnet ETH). The override puts the relayer key in the gateway container's environment, where `docker inspect` can read it: acceptable for a throwaway testnet key on your own machine, nowhere else.
2. `make up COMPOSE_EXTRA=deploy/compose/compose.testnet.yml`, then `allowancectl signup` and `allowancectl agent create`, and send the agent's wallet testnet USDC from the faucet. Set the delivery address with `PATCH /v1/owners/me` (`allowancectl` has no command for it).
3. Export `ALLOWANCE_TESTNET_SHOP_URL`, `ALLOWANCE_TESTNET_NFT` and `ALLOWANCE_TESTNET_AGENT_KEY`, then `make smoke-testnet`. It pays twice under one request ID and expects one payment.
4. Withdraw with `allowancectl agent withdraw <id> <address> 1.00 --key k1`, twice with the same key, and check one transfer on the explorer.

**`make down` deletes the database volume, and the sealed wallet keys with it.** Withdraw the agent's testnet USDC first, then `make down COMPOSE_EXTRA=deploy/compose/compose.testnet.yml`.

## Hosted demo

The hosted demo runs this gateway on a public address, `https://allowance.<your-host>`, with testnet money only: Base Sepolia's USDC, which has no value, and a card rail against a simulated issuer. Each new agent gets 2.00 testnet USDC from the faucet pool. The demo has no model key and no LLM runner, so visitors drive their agent with their own MCP client (ADR 0053). At 03:00 UTC the nightly reset sweeps the agents' wallets back to the faucet pool and rebuilds the database (ADR 0060). The reset refuses to run while the gateway answers, and nothing scales the gateway down yet, so an operator runs it by hand for now. At 03:10 UTC the CronJob `allowance-demo` runs the scripted demo agent, which signs up, waits for its faucet grant and reads its budget (ADR 0064). [`docs/demo.md`](demo.md) walks through the demo and says what it is not.

To rehearse it on Compose, run `make up COMPOSE_EXTRA=deploy/compose/compose.hosted.yml` and `make down COMPOSE_EXTRA=deploy/compose/compose.hosted.yml` afterwards. The faucet's pool is Anvil's public account 9, which starts empty, so `make test-e2e-hosted` mints it the MockUSDC it needs. On a local k3d cluster, `make k3d-check` brings the hosted base up, and `make k3d-demo` runs the nightly script from your machine against it. It refuses any kubectl context that is not `k3d-*`.

## Kubernetes (hosted)

`deploy/k8s/allowance` is the Kustomize base the hosted demo runs from (ADR 0059): a namespace `allowance`, its own Postgres, one gateway replica, a ConfigMap and an Ingress on a placeholder host, `allowance.localhost`, which the hosted deploy replaces. The Secret `allowance-secrets` is not in the base; [`secrets.example.env`](../deploy/k8s/allowance/secrets.example.env) lists its keys.

- `make images` builds the gateway image `allowance-gateway:$IMAGE_TAG` for this machine's platform, and `make images-arm64-check` builds it for arm64 and checks that it starts.
- `make hosted-secrets` writes the values once to the git-ignored `deploy/k8s/allowance/.env.hosted` and applies them, only to a `k3d-*` context (ADR 0061).
- `make k3d-check` builds, imports and applies all of it on a local k3d cluster named `allowance`, and waits for `/readyz`. `make k3d-down` removes the cluster. k3d and kubectl must be on PATH.
- The nightly reset is the CronJob `allowance-reset`, at 03:00 UTC, running `resetdemo` from the same image (ADR 0060). It sweeps each agent wallet's USDC to the faucet pool, waits for the transfers to confirm, then drops and recreates the schema and runs the migrations. It never deletes a row, so the activity log's insert-only trigger comes back with its table. It refuses unless `ALLOWANCE_RESET_CONFIRM` names the database, and while the gateway answers `/readyz`. Nothing in the cluster scales the gateway down yet, so `reset-cronjob.yaml` lists the steps an operator runs by hand.

## Repository rules

See [AGENTS.md](../AGENTS.md) for the rules every change follows, and [docs/adr/](adr/) for the recorded decisions. [`DECISIONS_AND_ARCHITECTURE.md`](../DECISIONS_AND_ARCHITECTURE.md) describes the system as built, with the decision log and the glossary in [GLOSSARY.md](../GLOSSARY.md).
