---
status: accepted
---

# A by-hand Base Sepolia smoke test

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

Allowance's `testnet` environment (Base Sepolia, chain 84532, Circle's testnet USDC) is described but no task ever ran on it, so the claim that switching chains is configuration only was untested.

Task A3.2 adds `make smoke-testnet`, run by hand like `make smoke`, never in `make test-e2e` or CI. The gateway runs against Base Sepolia through a public RPC URL. An agent's wallet is funded with faucet USDC from an owner's test wallet, and the agent buys one NFT from Shop3 deployed on Base Sepolia (Shop3's matching task). It passes when the USDC left the agent's wallet once, the NFT is at the owner's delivery address, and the purchase is `approved` with the transaction hash. It depends on Shop3's Base Sepolia task.

Keys for the test wallets come from the local environment and are never committed. The RPC URL and the USDC address are configuration, never constants in code. Circle's faucet gives 20 testnet USDC per address every 2 hours, and the shop's wallet needs Base Sepolia ETH for gas from a faucet; both are filled by hand in a browser.

## Considered Options

- **A by-hand testnet task now (chosen).** Proves the real-chain path early, while a fix is cheap.
- **Leave it for Drizzle and Pour's demo milestone.** Less work now, but a real-chain bug (a signing domain, gas, an RPC limit) would surface right before a demo. Rejected.
- **Run it in CI.** Catches regressions automatically, but faucet limits and public RPC rate limits make it flaky, and CI would need funded keys. Rejected.

## Consequences

- One more pull request; the task changes no code path, only configuration and a script.
- A failed run can be a faucet or RPC problem, not a bug; the script says which call failed.
