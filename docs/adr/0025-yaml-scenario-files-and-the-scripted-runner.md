---
status: accepted
---

# Scenarios are YAML files run by a scripted MCP client that provisions its own agents and injects faults

Picked by Claude on Denton's delegation, 2026-12-05.

The acceptance scenarios B4, B5, B6 and B9 must run as automated end-to-end tests and be showable live by `make demo`. One scenario file serves both, and the file is the whole scenario: who the agents are, what they are given, and what they do.

## Decision

- **A scenario file is `agents` plus `steps`.** An agent has an `id`, `rules` (`per_purchase`, `daily`, `any_seller`, `allowed_sellers`), an optional `fund` (minted to its wallet), `frozen`, and `expires_in` (an expiry that long after creation). A step is exactly one of: a tool call (`tool`, `args`, `expect`, optionally `agent`, `times` and `parallel`), a `fault` (`pause` or `unpause` a Compose service) or a `wait`. The files are in `scenarios/` (`b4.yaml`, `b5.yaml`, `b6.yaml`, `b9.yaml`).
- **The runner provisions the agents itself.** `internal/scenario` signs an owner up (or logs in), creates each agent through the owner API (`internal/ownerclient`), mints its funds on the local chain (`internal/devchain`: Anvil's unlocked first account calls the token's open `mint`, no key in the repo), freezes it if asked, and connects an MCP client with that agent's own key. The key never leaves the process. `cmd/runner --brain=script --scenario=<file>` is a thin wrapper; it uses a throwaway owner unless `ALLOWANCE_OWNER_EMAIL` and `ALLOWANCE_OWNER_PASSWORD` are set. `--brain=llm` is refused until the next epic builds it. The end-to-end tests (`test/e2e/scenarios_test.go`) call the same package, so a passing test is a passing demo.
- **Expectations are a subset match on the tool's structured result.** A map in `expect` must be present in the result with equal values; a list must have the same length and match element by element; numbers compare through JSON. Three sentinels cover what equality cannot: `<nonempty>` (a non-empty string, for a payment reference), `<txhash>` (`0x` and 64 lower-case hex digits, added with the NFT scenario to check a payment reference is a transaction hash) and `<absent>` (the key is not there, which is different from `false`: `retryable` appears only beside a reason). A mismatch names the step and the path and stops the run.
- **`times` repeats one call and requires the same reply every time; `parallel` sends them at once.** That is B6: the same request sent twice and then twenty times at once must pay once and answer the same each time. The balance and the purchase list are checked after.
- **Faults use `docker compose pause`.** A fault step runs `docker compose -f deploy/compose/compose.yml pause <service>` (and `unpause`), and the runner unpauses anything it paused when the scenario ends, even on failure. Pausing keeps the container's state, which matters for Anvil: stopping it would lose the deployed token. No new image or service is added. The three B9 faults are:
  - **The seller is down:** a URL on the allowed seller's host at a port nothing listens on (`http://seller:9/...`). The connection is refused, which maps to `seller_error`; a paused seller would time out and map to `processor_unavailable`, a different case.
  - **The chain RPC is down:** the `anvil` service is paused. The first payment of the file lets the gateway read and cache the token's signing domain; the outage is then met at the balance read, which has its own 5-second limit, and the answer is `processor_unavailable`.
  - **A signed payment expires:** the sample seller's `/hold/{id}` path asks for the usual price with a 2-second window, takes the signed payment and answers 503 without settling it. The gateway reads the token, finds the authorization unspent, and expires the purchase ten seconds after the window closes (about twelve seconds in all) as `payment_expired`.
- **Amounts are strings.** `go.yaml.in/yaml/v3` v3.0.5 decodes an unquoted `1.50` in a free-form map as a float, and a float into an integer field is truncated without an error (found by Shop3's catalog loader, 2026-12-05). In typed string fields the library keeps the text as written (tested with `fund: 5.00`), so agent fields are safe, and `Parse` refuses a float anywhere in `args` or `expect`, so a rounded amount can never reach a payment or an expectation. Parsing is strict: unknown fields are an error.
- **Library.** `go.yaml.in/yaml/v3` v3.0.5 (`go 1.16`, already in the module as an indirect dependency of go-ethereum and testcontainers; it is now direct). It is the maintained successor of `gopkg.in/yaml.v3`. Docs read: https://pkg.go.dev/go.yaml.in/yaml/v3 (2026-12-05).

## Considered Options

- **A self-contained file that provisions its own agents (chosen)** against **a file of tool calls only, with `allowancectl` creating the agent beforehand.** B5 needs five agents in five states and B9 needs funds and outages mid-run; spread over a shell script they could not be shown with one command or reused by the test.
- **Faults by pausing a container (chosen)** against **a fault-injecting proxy or a new image.** A proxy is a new moving part with its own ADR; `pause` is one docker command.
- **A fault step in the file (chosen)** against **faults only in the Go test.** The file then tells the whole B9 story, and `make demo`-style runs of it show it live.
- **A seller path that never settles (chosen)** against **advancing Anvil's clock.** Moving the chain's time would also move it for every other test and the seller's other payments.
- **JSON scenario files** against **YAML.** JSON has no comments, and the scenario files explain themselves in comments.
- **A bespoke assertion language** against **a subset match with two sentinels.** The result is already structured JSON; nothing more is needed yet.

## Consequences

- A funded agent needs the local chain: the runner mints through Anvil's unlocked account, so it works against the local stack only. A scenario against a real chain would need funded agents made another way.
- B9 takes about thirty seconds, most of it the expiry wait. A `fault` step needs the docker CLI on the machine that runs the runner.
- A scenario that pauses `anvil` while another test runs against the same stack would break that test: the end-to-end tests run one at a time.
- The chain-down case depends on the gateway having read the token's signing domain before the outage. A cold gateway with a hung RPC would wait on that first read until the caller gives up, because the read has no timeout of its own; the file warms it first, and the gap is noted for the pay flow.
