---
status: accepted
---

# Testnet faucet pool

Picked by Claude, approved by Denton, 2026-12-07. Builds on [ADR 0045](0045-withdrawals-through-a-relayer.md) and [ADR 0053](0053-hosted-mode.md).

## Context

A new agent has a zero wallet. On the hosted gateway a visitor cannot try a purchase until the wallet holds testnet USDC, and the operator cannot fund every visitor by hand. A pool that anyone can draw on is a drain, so the pool needs a bound that holds however many addresses a visitor uses, and a grant must reach its agent at most once.

## Decision

- **Hosted only.** The faucet is on when `ALLOWANCE_HOSTED` is set and `ALLOWANCE_FAUCET_KEY` is set. Outside hosted mode nothing here runs.
- **The grant is written with the agent.** Creating an agent (`POST /v1/agents`) writes a `pending` grant in the same transaction, if today's count is below `ALLOWANCE_FAUCET_PER_DAY`. The count is a row per UTC day, raised by a conditional update, so twenty concurrent creates at a cap of five make exactly five grants. The response shape does not change. An agent with no grant is still created, with a zero balance.
- **The reconciler sends the grant.** It signs an EIP-3009 `transferWithAuthorization` from the pool address with nonce `keccak256(grant ID)`, and submits it through the relayer from ADR 0045. The signer, the relayer and the `authorizationState` settler are reused, not copied.
- **A lost reply is settled, not resent.** `authorizationState(nonce)` settles a grant whose reply was lost. A sent grant is never sent again under another nonce.
- **A pool that cannot pay fails the grant.** If the pool's token balance is below the grant, or no key is set, the grant becomes `failed` with the reason `pool_empty`, and its day slot is given back by a conditional decrement.
- **The amount.** `ALLOWANCE_FAUCET_GRANT` defaults to `2.00` USDC, allowed from 0.10 to 10.00, parsed with the money parser into micros. One grant covers one sample purchase of 1.50 USDC with room to spare.
- **The key.** `ALLOWANCE_FAUCET_KEY` is 64 hex characters, read from the environment only, and never logged or returned. The local hosted rehearsal uses a development key, documented as local only.

## Considered Options

- **Grant written in the creation transaction, sent by the reconciler (chosen)** against **a synchronous send inside `POST /v1/agents` (rejected).** A slow or hung RPC would hold the request and a pool connection. Withdrawals already work this way.
- **A daily count plus the pool balance check (chosen)** against **a pool floor only (rejected).** A floor does not bound how much a day can drain, and a per-address limit does not stop a visitor with many addresses. The count bounds the pool whatever the addresses.
- **Per-IP limits alone (rejected).** Covered by ADR 0056, but not enough on their own.

## Consequences

- At the defaults the pool can pay at most 100 USDC a day: 50 grants of 2.00. The pool's balance is the second bound.
- A visitor sees the grant once the reconciler's next pass sends it, not at creation.
- The pool key sits on the hosted machine. A leak drains at most the pool's balance. Rotating it is a manual step on the machine, not a feature of the gateway.
- Defaults change by environment variable, without code.
