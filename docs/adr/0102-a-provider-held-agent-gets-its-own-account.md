---
status: accepted
---

# A provider-held agent gets its own account at the provider when it is created

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Adds to ADR 0085.

## Context

ADR 0085 makes Coinbase CDP the first custody provider and has the operator supply its keys in configuration. It does not say how each agent's wallet comes to exist at the provider. Each agent has its own wallet, and the spending limits and the wallet balance check rest on that.

## Considered Options

- **The gateway asks the provider for one account per agent at creation (chosen).**
- **The owner pastes the address of an account they made.** Rejected as the default: a manual step per agent. It is the fallback (see below).
- **One shared account for every agent.** Rejected: agents would share a balance, and one agent's spending could empty another's wallet.

## Decision

- A provider is on when its settings are present: `ALLOWANCE_CUSTODY_CDP_KEY_ID`, `ALLOWANCE_CUSTODY_CDP_KEY_SECRET` and `ALLOWANCE_CUSTODY_CDP_WALLET_SECRET`, with `ALLOWANCE_CUSTODY_CDP_URL` to point tests at a fake. At most one provider. The three secrets are treated like every other secret. A provider is refused in hosted mode.
- Creating a provider-held agent asks the provider for a new account named after the agent's ID, before the agent row is written. The reply's address becomes the agent's wallet address. If the agent is then not written, an empty account is left at the provider; it holds no money and is not cleaned up.
- A payment or a withdrawal asks the provider to sign the payment's 32-byte hash. The chain code already checks any signature against the wallet's address and refuses one that does not match, which is the check ADR 0085 asks for.
- A provider that fails or times out declines the purchase with a retryable reason. A provider call has its own timeout and is never made while a database lock is held.
- The adapter is written against the provider's REST API with the standard library, and tested against a fake that mimics it. The task reads the provider's current documentation first. If its API has no call that creates an account with these keys, the task falls back to the owner supplying an existing account's address at creation, and says so in its pull request.
- The documents say the adapter has not run against a real account until Denton has checked it with his own.

## Consequences

- A live check needs a provider account and keys from Denton.
- Agent creation depends on the provider being reachable, for provider-held agents only.
- A second provider is a second adapter and a second set of settings; the routing signer of ADR 0099 picks by the name stored with the agent.
