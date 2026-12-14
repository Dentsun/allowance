---
status: accepted
---

# Coinbase CDP is the first custody provider

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-11.

## Context

A provider-held wallet (ADR 0084) needs at least one real provider. Checked on 2026-12-11: Coinbase CDP, Privy, Turnkey and Crossmint can all sign what an x402 payment needs. CDP has a call that signs a 32-byte hash (`POST /v2/evm/accounts/{address}/sign`), which is what the gateway's signer already asks for. Its two request tokens (EdDSA and ES256) can be built with Go's standard library.

## Considered Options

- **Coinbase CDP (chosen).** Coinbase started x402, so people trying x402 are likely to have an account.
- **Turnkey.** Rejected as the first: self-serve sign-up is confirmed, but it is less known to this audience.
- **The interface only, no provider.** Rejected: a custody wallet would not actually be supported.

## Decision

- The first provider adapter is Coinbase CDP, written against its REST API with no new dependency.
- The operator supplies the CDP API key and wallet secret in configuration. They are treated like every other secret.
- Until it has run against a real CDP account, the adapter is tested against a fake and the documents mark it as not yet verified live.

## Consequences

- The format of the signature CDP returns is not documented, so the adapter checks the signature against the wallet's address and refuses one that does not match.
- A live check needs a CDP account and keys from Denton.
- Whether a free account works on the Base Sepolia testnet is not confirmed.
