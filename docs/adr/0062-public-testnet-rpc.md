---
status: accepted
---

# Public testnet RPC

Picked by Claude on Denton's sprint-5 delegation, 2026-12-07. Builds on [ADR 0011](0011-base-sepolia-smoke-test.md) and [ADR 0059](0059-hosted-deploy-shape.md).

## Context

The hosted gateway pays on Base Sepolia, with Circle's testnet USDC at `0x036CbD53842c5426634e7929541eC2318f3dCF7e`. It needs a JSON-RPC endpoint. A provider URL often carries an API key, which would make it a secret.

## Decision

- **`ALLOWANCE_CHAIN_RPC_URL=https://sepolia.base.org`,** Base Sepolia's public endpoint. It needs no key, so it sits in the ConfigMap with `ALLOWANCE_CHAIN_ID=84532`.

## Considered Options

- **The public endpoint (chosen).**
- **A paid provider with a key (rejected for now).** It would be a money and secrets decision for Denton.

## Consequences

- The public endpoint is rate-limited. If it limits the demo, that is a new ADR at deploy time, and the URL moves to the Secret.
- The gateway does not call the RPC at start, so `/readyz` does not depend on it.
