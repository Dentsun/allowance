---
status: accepted
---

# The custody kind is a field of the agent, fixed when the agent is created

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Adds to ADR 0084. Amends ADR 0014.

## Context

ADR 0084 gives a wallet one of three custody kinds: `gateway`, `owner` or `provider`. Today every agent row must have a wallet address and a reference to a key the gateway holds, and one signer serves every agent.

## Considered Options

- **A custody column on the agent (chosen).** Each agent has exactly one wallet, so the kind belongs with the address.
- **A separate wallets table.** Rejected for now: it prepares for several wallets per agent, which nobody has asked for, and every read of an agent would gain a join.
- **Infer the kind from the key reference.** Rejected: the rules, the pages and the API need the kind as a field of its own.

## Decision

**Storage and the API**
- `agents` gains `wallet_custody` (`gateway`, `owner` or `provider`), default `gateway`. `wallet_key_ref` becomes optional: a gateway-held wallet keeps its sealed key's reference, an owner-held wallet has none, and a provider-held wallet stores the provider's name and account (`<provider>:<account>`).
- Creating an agent takes an optional `wallet` object: `custody`, and for `owner` the wallet's `address`. The address must carry a valid checksum, like a withdrawal address, and no two agents may share one. With no `wallet` object the agent is gateway-held, as today.
- An agent's reply shows `wallet_custody`. The kind never changes; an owner who wants another kind makes a new agent.
- The gateway does not ask for proof that the owner controls an owner-held address. The first payment is that proof: nothing can be paid from the address without its signature.

**What each kind can do**
- Owner-held: every purchase needs a confirmation (ADR 0082). The reservation sets the flag from the custody kind, whatever the rules say, and the rules API refuses any `confirm` setting but `always` for such an agent. Withdrawals are refused with `409 wallet_not_gateway_held`: the gateway cannot sign for the address (ADR 0084).
- Provider-held: pays unattended; the provider signs when asked (ADR 0102). Offered only when a provider is configured, and never in hosted mode. Asking for it otherwise is refused with `409 custody_not_offered`.
- The faucet, the balance read and refunds need only the address and work for every kind.

**Who signs**
- The chain code keeps asking one signer. That signer routes by kind: the software signer of ADR 0014 for `gateway`, the provider's adapter for `provider`. There is no signer for `owner`; the pay flow uses the signature the owner sent (ADR 0100), and a request to sign for an owner-held wallet is an error.

## Consequences

- Existing agents become `gateway` by the column's default, with no data change.
- The demo reset tool rebuilds gateway-held wallets only and leaves the others alone.
- Moving to a wallets table later is a migration and a change to the reads; the API field stays.
