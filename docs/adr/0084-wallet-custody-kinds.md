---
status: accepted
---

# A wallet's key is held by the gateway, the owner or a provider

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11. Amends ADR 0014.

## Context

The gateway makes and holds every wallet key (ADR 0014). Owners also want to pay from a wallet they hold themselves, and from a wallet held by a custody company.

## Considered Options

- **Three custody kinds behind the existing signer (chosen).**
- **Gateway-held only.** Rejected: not what the tool is for.
- **An owner-held wallet signs a general spending permission.** Rejected: the gateway could then spend without the owner, which defeats holding the key yourself.

## Decision

A wallet is the USDC address an agent pays from. It has one custody kind:

- **`gateway`:** as today. The agent can pay unattended.
- **`owner`:** the gateway never has the key. Every payment is a confirmation (ADR 0082) in which the owner signs. The event carries one exact payment to sign: the amount, the payee, a one-time number derived from the purchase, and an expiry just past the confirmation deadline. The confirm call carries the signature. The gateway checks that the signature comes from the wallet's address before sending it.
- **`provider`:** a custody company signs when the gateway asks (ADR 0085 is the first).

The built-in confirmation page has a button that signs with the owner's browser wallet, so an owner-held wallet works with no host app.

## Consequences

- A signature from an owner-held wallet pays once at most, by the same one-time number that protects a gateway-held payment.
- An owner-held wallet can never pay unattended, and the gateway cannot withdraw from it.
- Each custody kind is one implementation of the signer; adding a fourth does not change the others.
