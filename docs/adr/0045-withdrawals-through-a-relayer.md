---
status: accepted
---

# Withdrawals: owner-only, under the wallet lock, signed by the agent wallet and sent by a relayer

Picked by Claude, approved by Denton with the sprint-3 plan, 2026-12-06. Builds on [ADR 0013](0013-mock-usdc-and-forge-std.md), [ADR 0014](0014-keystore-signer-and-agent-keys.md), [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md) and [ADR 0024](0024-idempotency-keys.md).

## Context

An owner needs to take USDC back out of an agent's wallet. The agent wallet holds USDC but no gas. A withdrawal must not race a `pay_x402` below the wallet's reservations (P2), must land at most once however often it is retried, and must not need a key in local development.

## Decision

- **Owner-only `POST /v1/agents/{id}/wallet/withdrawals {to_address, amount}`**, with an `Idempotency-Key`. Never an MCP tool, so no destination ever comes from the model.
- **Under the agent row lock**, the amount must fit the wallet balance minus open wallet reservations and pending withdrawals (P2). Pending withdrawals count in `WalletReservedTotal`.
- **Not counted against the daily limit:** a withdrawal is the owner moving their own money, not the agent spending.
- **The agent wallet signs EIP-3009 `transferWithAuthorization`** with nonce `keccak256(withdrawal ID)`; a relayer submits it and pays gas.
- **Relayer:** when `ALLOWANCE_RELAYER_KEY` is set, it signs (never logged). Only when no key is set and the chain is 31337, Anvil's pre-funded unlocked account sends by `eth_sendTransaction` (the `internal/devchain` pattern, no key). Otherwise withdrawals are off with a plain error.
- **A lost reply is settled by `authorizationState(nonce)`;** nothing is ever resubmitted under a new nonce.
- Withdrawal rows have a status (`pending`, `submitted`, `confirmed`, `failed`), an idempotency link and `updated_at`.

## Considered Options

- **EIP-3009 through a relayer (chosen)** against **funding each agent wallet with gas (rejected):** every wallet would need ETH topped up, and a wallet out of gas strands its USDC.
- **Anvil's unlocked account in local (chosen)** against **a relayer key in local too (rejected):** local and CI would need a key, a hard stop.
- **A nonce derived from the withdrawal ID (chosen)** against **a random nonce (rejected):** a retry after a lost reply could then pay twice.

## Consequences

- Testnet withdrawals need a funded relayer key in the local env; that is part of the by-hand testnet session.
- Key mode is tested with a generated key, never a real one.
- A withdrawal and a payment share the wallet lock, so they serialise per agent.
