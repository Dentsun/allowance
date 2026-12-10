# The hosted demo

The hosted demo is Allowance running on a public address with testnet money only (ADR 0053). It shows what the gateway does for an agent: its own wallet, owner rules, a record of every spend and an activity log. It needs no model: visitors drive their agent with their own MCP client, and the gateway never holds a model key.

## Walk through it

1. **Sign up** on the public URL (see the Hosted demo section of [`development.md`](development.md#hosted-demo)). The page says it is a demo. Use any email address; it is never mailed.
2. **Create an agent** and set its rules: a per-purchase cap, a daily limit and which sellers it may pay. The agent key and wallet address appear once, so copy them.
3. **Read the faucet grant.** A new agent gets 2.00 testnet USDC from the faucet pool (ADR 0055), sent within about a minute. The agent page shows it as the wallet balance, with nothing reserved. By default the pool gives at most 50 grants a day.
4. **Give the agent a task.** Queue one on the agent page, or connect your own MCP client with the URL and header the page shows (see [`docs/clients.md`](clients.md)) and call `start_task`.
5. **Watch the activity log.** Each tool call the agent makes is one row, live, with secrets removed. The log is insert-only (ADR 0041).
6. **See the purchase.** A payment the rules allow shows as a purchase with its amount and transaction hash. One they decline shows the rule and the numbers it compared, such as "over the per-purchase cap of 1.50". The hosted demo has no seller of its own yet, so a purchase needs an https x402 seller that you point the agent at, until the hosted Shop3 sells over x402 (ADR 0064).

## What the demo is not

- **Testnet money only.** The USDC is Base Sepolia's test token. It has no value, and nothing here moves real money.
- **The card rates are modelled.** The card rail runs against a simulated issuer, so card balances, limits and fees are not a real bank's.
- **No model and no LLM runner.** A hosted gateway refuses a model key at start, and `runner --brain=llm` refuses on a hosted gateway. Nothing on the server writes an agent's decisions.
- **It is rebuilt every night.** At 03:00 UTC the agents' wallets are swept back to the faucet pool and the database is dropped and recreated (ADR 0060), so your account, agents and keys do not survive it. The reset CronJob refuses to run while the gateway answers, and nothing scales the gateway down yet, so an operator runs the reset by hand (ADR 0060). A night can pass without a reset; do not rely on either.

## The nightly script

At 03:10 UTC the CronJob `allowance-demo` runs `scenarios/demo-hosted.yaml` with the script brain, so the hosted gateway shows a fresh, working run every day: a new agent waits for its faucet grant and reads its budget (ADR 0064). It pays no seller. The sample seller of the local stack is plain http and is refused by a production gateway, and the hosted Shop3 does not sell over x402 yet; one `pay_x402` step is added to the script when it does.

## Run it yourself

- **On the local stack:** `make demo` starts the stack with `make up` and runs scenario B4: an agent pays the sample seller three times and is declined on the fourth. `make down` stops it.
- **The hosted rehearsal on Compose:** `make test-e2e-hosted` runs the full demo scenario, `scenarios/demo.yaml`, which also pays the sample seller from the faucet grant.
- **On a k3d cluster:** `make k3d-check` brings the base up, then `make k3d-demo` runs the nightly script against it from your machine. It refuses any context that is not `k3d-*`.
