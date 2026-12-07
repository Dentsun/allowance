---
status: accepted
---

# The sprint-3 combined smoke runs two local chains

Picked by Claude, approved by Denton with the sprint-3 plan, 2026-12-06. Amends [ADR 0031](0031-combined-setup-builds-sibling-repos.md) and [ADR 0038](0038-smoke-joins-drizzle-by-a-bridge-network.md).

## Context

ADR 0038 starts Drizzle and Pour with its Postgres, Kafka, Temporal and services stacks and joins it by the `allowance-smoke` network. In sprint 3 Drizzle settles on-chain: its settlement runs on its own `chain` stack (its Anvil and its own copy of `MockUSDC`), and adds a signer, treasury and recon. B18 needs Drizzle's trace store. This repo's Anvil holds the agent wallets and Shop3's NFT sales. The question is whether the two repos share one chain in `make smoke`.

## Decision

- **Two chains.** Drizzle settles on its own `chain` stack; this repo's Anvil keeps the agent wallets and Shop3's NFT sales.
- **`DRIZZLE_STACKS` gains `chain` and `obs`** (Tempo, for B18), plus the services Drizzle's settlement work adds (signer, treasury, recon).
- **Drizzle's collector joins `allowance-smoke`**, so the gateway's spans reach it.
- **Memory is re-measured in A5.5** against the 12 GB budget; if it is over, `obs` runs only for the B18 step.

## Considered Options

- **Two chains (chosen).** Drizzle settles exactly as its own suites run it, and neither repo learns the other's token address.
- **Point Drizzle at this repo's Anvil (rejected).** Cross-repo environment wiring that Drizzle's own tests never exercise.

## Consequences

- Two local chains, which matters only for realism; the by-hand testnet session uses one USDC.
- More containers: the memory figure in ADR 0038 no longer holds until A5.5 measures it again.
- A Drizzle change to its `chain` or `obs` stack names breaks this setup, and is found here.
