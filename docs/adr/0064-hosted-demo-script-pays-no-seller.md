---
status: accepted
---

# The nightly hosted demo shows the faucet grant and pays no seller

Picked by Claude on Denton's sprint-5 delegation, 2026-12-07. Builds on [ADR 0053](0053-hosted-mode.md), [ADR 0055](0055-testnet-faucet-pool.md), [ADR 0059](0059-hosted-deploy-shape.md) and [ADR 0060](0060-nightly-reset-rebuilds-the-schema.md).

## Context

A CronJob runs the scripted demo agent ten minutes after the nightly reset, so the hosted gateway always has a fresh run to show that the product works without a model. The scenario written for the Compose rehearsal, `scenarios/demo.yaml`, pays the sample seller at `http://seller:8080/nft/1`. In the cluster that cannot work:

- there is no sample seller, and it settles through Anvil's unlocked account, so it cannot run on Base Sepolia;
- the hosted gateway is `ALLOWANCE_ENV=production`, which refuses a plain-http seller (ADR 0032);
- the hosted Shop3 does not sell NFTs yet, so there is no https seller to point at.

## Decision

- **The CronJob `allowance-demo` runs a second scenario, `scenarios/demo-hosted.yaml`.** A new agent waits for its faucet grant and reads its funded budget. It makes no payment. `scenarios/demo.yaml` and its two tests are unchanged and keep proving the whole path on the Compose rehearsal.
- **It runs `runner --brain=script` from the gateway image, with `ALLOWANCE_HOSTED=true`, no model key and no Secret.** The runner needs no key, since a hosted runner never mints. The image gains the `runner` binary and the scenario file. The runner reaches the gateway at the in-cluster Service, `http://gateway:8081`.
- **03:10 UTC, `concurrencyPolicy: Forbid`, one try, stopped at five minutes.** The reset may start up to 30 seconds late (`startingDeadlineSeconds: 30`) and is stopped 540 seconds after it starts, so it ends by 570 seconds after 03:00 and the two never overlap. A test pins that sum.
- **When the hosted Shop3 sells over x402, one `pay_x402` step with its https URL is added to `demo-hosted.yaml`.** The test `TestCronJob_DemoHasNoModelKeyAndNoLLMBrain` already refuses a plain-http payment step.

## Considered Options

- **Run `demo.yaml` as it is (rejected).** The pay step is declined every night, so the Job would fail on a healthy gateway and the failure would mean nothing.
- **A sample seller in the cluster, with plain http allowed (rejected).** `ALLOWANCE_SELLER_HTTP_HOSTS` is refused in production (ADR 0032), and the seller needs a node with an unlocked account.
- **A seller over https in the cluster (rejected).** It is a new service and a new image, and it would need a funded testnet settlement path of its own.
- **Point `demo.yaml` at the hosted Shop3 (deferred).** Whether the hosted Shop3 sells NFTs is a sprint-6 question.

## Consequences

- The nightly run proves sign-up, the faucet and the budget read on the hosted gateway. It does not prove a payment there; `make test-e2e-hosted` and `make demo` do that locally.
- The Job fails until the faucet pool and relayer keys are in the Secret and the pool is funded (the grant never arrives). That failure is the signal that Denton's testnet funding step is not done yet.
- The Job needs the gateway up at 03:10. Until the reset's gateway scale-down is automated (ADR 0060), the operator scales it back to one after the reset.
