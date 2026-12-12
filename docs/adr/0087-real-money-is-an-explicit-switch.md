---
status: accepted
---

# Real money needs an explicit switch

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11.

## Context

The README says the project is for testnet and local use, but the configuration accepts any chain ID. One wrong setting would spend real USDC. Denton wants test money and real money to be one configuration step apart, not a different build.

## Considered Options

- **Known test chains work as today; anything else needs a switch (chosen).**
- **Leave it to the operator.** Rejected: a real payment could happen by accident.
- **Refuse real chains entirely.** Rejected: the tool should be usable with real money by someone who chooses that.

## Decision

- The gateway knows a short list of test chains (the local chain and Base Sepolia to start).
- On any other chain it refuses to start unless a real-money setting names the payment method, for example `wallet`. A card source that is not a test one needs the same setting to name `card`.
- With real money on, the start-up log says so and the owner pages show a banner.
- With real money on, new agents default to confirming every purchase (ADR 0082).

## Consequences

- Real money is always a deliberate act, per payment method.
- A new test chain is one line in the list.
