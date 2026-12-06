---
status: accepted
---

# The x402 v2 exact-scheme client is written here

Picked by Claude on Denton's delegation, 2026-12-05.

The wallet pays x402 sellers by signing an EIP-3009 authorization. This ADR fixes the wire format the gateway reads and writes, how the signature is built, and what the balance read does. It is `internal/x402` (headers only, no keys, no network) and `internal/wallet` (`Chain`: domain, balance, signing), plus the sample seller in `examples/seller`. The pay flow that calls them is ADR 0017's task.

## Decision

- **Written here, no x402 library.** The protocol part the gateway needs is three headers and two JSON shapes. Specs read 2026-12-05 from the `coinbase/x402` repository, `main` branch: `specs/x402-specification-v2.md`, `specs/schemes/exact/scheme_exact_evm.md` and `specs/transports-v2/http.md` (https://github.com/coinbase/x402). Facts taken from them:
  - Headers: `PAYMENT-REQUIRED` (seller to client, on the 402), `PAYMENT-SIGNATURE` (client to seller, on the retry) and `PAYMENT-RESPONSE` (seller to client, the settlement). Each holds base64 (standard alphabet, padded) of one JSON object. The 402 body is not part of the protocol.
  - `PaymentRequired`: `x402Version` (must be 2), optional `error`, `resource` (`url`, ...), `accepts[]`. An option has `scheme`, `network`, `amount`, `asset`, `payTo`, `maxTimeoutSeconds`, `extra`. `network` is CAIP-2 (`eip155:31337`); `amount` is a string of token base units; for EIP-3009 `extra` carries `name` and `version`, and an optional `assetTransferMethod` that defaults to `eip3009`.
  - `PaymentPayload`: `x402Version`, optional `resource`, `accepted` (the chosen option, echoed back) and `payload`: `signature` (hex, 65 bytes) and `authorization` with `from`, `to`, `value`, `validAfter`, `validBefore` (decimal strings) and `nonce` (0x hex, 32 bytes). `SettlementResponse`: `success`, `errorReason`, `payer`, `transaction`, `network`.
  - Status codes: 402 for a missing or failed payment (the failure carries `PAYMENT-RESPONSE` with `success: false`), 400 for an invalid payment, 200 for success.
- **Which option.** The first option with scheme `exact`, the configured network, the configured token as `asset` (compared without case) and the EIP-3009 transfer method. None means the pay flow declines as `seller_error`. A seller header is untrusted: it is capped at 64 KiB, must decode to exactly one JSON value with version 2 and at least one option, and the amount must be a positive run of digits that fits `int64` (no sign, fraction, exponent, space or leading zero). The seller's `extra` is kept as sent and echoed back unchanged.
- **The domain is read from the token, never from the seller.** `name()` and `version()` are called on the configured token once and cached; the node's chain ID must equal the configured one, or signing fails. A seller's `extra.name` and `extra.version` are ignored.
- **The nonce is `keccak256` of the purchase ID's text**, the 36 ASCII characters of the canonical lower-case UUID, not its 16 raw bytes. `wallet.Nonce` and `SignX402` take a `uuid.UUID` and hash `String()`, so no other text can reach the hash. Anyone holding a purchase ID, the owner reading a purchase or an operator with a block explorer, can recompute it with `cast keccak <id>`. Withdrawals use the same rule. The EIP-712 hash needs Keccak-256, so `go-ethereum`'s `crypto.Keccak256` is used: the standard library's `crypto/sha3` is FIPS SHA-3 and gives different bytes.
- **The window.** `validAfter` is 0 and `validBefore` is now plus the option's `maxTimeoutSeconds`, at most 60 seconds, from `clock`. A fixed 0 because the token needs `validAfter` strictly below the block time, and "now" fails when the block lands in the same second or the chain's clock runs behind. The option's window is refused when it is zero or negative. A retry after the window signs the same nonce with a later `validBefore`, so the token still allows only one of the two to land.
- **The signature** is the 65 bytes `r || s || v` with `v` 27 or 28, from the `Signer` of ADR 0014 over the EIP-712 digest. The digest is hashed in `internal/wallet/eip3009.go` (about 25 lines, no typed-data library) and a known vector is tested: the same key and message signed with Foundry's `cast wallet sign --data` gives the same bytes, and `MockUSDC` on Anvil accepts the result, once, and refuses a repeat of the nonce and a payment whose window has ended.
- **The balance.** `Chain.Balance(ctx, address)` calls `balanceOf` and implements `budget.BalanceReader` (ADR 0015). It is cached for 5 seconds per wallet through `clock`. Errors are not cached. A balance that does not fit `int64` is an error. `Chain.Invalidate(address)` drops the entry and also stops a read that began before it from being cached; the pay flow calls it after it moves the money, before it commits the reservation. Several gateway processes would each keep their own cache, which is fine for one.
- **The sample seller** sells NFTs at `/nft/{id}` for a fixed price (1.50 USDC by default), answers 402 with a `PAYMENT-REQUIRED` header, and on a retry checks the payment against its own terms (never against what the client says), then submits `transferWithAuthorization` through Anvil's unlocked default account with `eth_sendTransaction`: no key is held or committed, and it works on a local chain only. A settlement failure is 402 with `errorReason: settlement_failed`; the node's own text stays in the seller's log. On Compose it listens on `seller:8080` with no host port.
- **Configuration.** `ALLOWANCE_CHAIN_RPC_URL` (default `http://localhost:8546`; it may hold a provider key, so it is never printed), `ALLOWANCE_CHAIN_ID` (default 31337) and `ALLOWANCE_TOKEN_ADDRESS` (required, no default: a literal address on a line named for a token is read by the secret scanner as an API key, so Compose sets it from a YAML anchor). The gateway does not use them until the pay flow lands.
- **Dependencies.** No new module: `go-ethereum` v1.17.11 (ADR 0014) now also supplies `accounts/abi`, `ethclient`, `rpc` and `common`. The module still builds on Go 1.25.4 with `CGO_ENABLED=0`, and `go.sum` gains the indirect modules those packages need (KZG and BLS libraries).

## Considered Options

- **Write the client (chosen)** against **a third-party x402 SDK.** The SDKs change often and bring their own facilitator and wallet abstractions; the gateway needs only the exact scheme on one chain, and a hand-written parser can be strict about untrusted input.
- **Hash the nonce from the 16 UUID bytes.** Equal in strength; rejected because the text is what every other system shows and what a person can hash.
- **`validAfter` = now minus some seconds** against **0.** A past time still depends on the chain's clock; 0 depends on nothing and `validBefore` alone bounds the payment.
- **Hash the typed data with `go-ethereum`'s `apitypes`.** It would work, but the JSON-shaped type tables hide what is signed; the explicit hash is shorter and checked against an outside implementation.
- **The sample seller using a facilitator service or its own funded key.** Rejected: both need a key or a service the local stack does not have. An unlocked Anvil account needs neither.
- **Permit2 and `upto` schemes.** Out of scope: an option that asks for them is skipped.

## Consequences

- A1.7 maps `ErrUnsupportedRequirements` and a missing option to `seller_error`, and must call `Invalidate` after it moves money and before it commits (ADR 0015's read order depends on it). It also needs a read of `authorizationState` for settling after an error; that call is not built here.
- The amount, payee and asset in a signature come only from the seller's 402 option, never from the model. A1.7 compares the payee with the owner's record before it signs (the `payment_mismatch` rule).
- The sample seller does not verify the signature itself before settling; the token does, on-chain. A seller that must not spend gas on bad signatures would recover the signer first.
- Moving to Base Sepolia changes configuration only if Circle's testnet USDC reports `name()` "USDC" and `version()` "2", which the domain read confirms at first use.
