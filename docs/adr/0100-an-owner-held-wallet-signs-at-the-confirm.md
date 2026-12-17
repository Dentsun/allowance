---
status: accepted
---

# An owner-held wallet signs at the confirm, with an expiry the signer sets, at most five minutes ahead

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Amends ADRs 0084 and 0090.

## Context

A wallet payment is a signed authorization: move this amount of USDC from this address to this payee, valid until a given time, with a one-time number. ADR 0084 says that for an owner-held wallet the waiting event carries one exact payment to sign, with "an expiry just past the confirmation deadline". ADR 0090 left the mechanics to this decision.

The wait can be set as long as 24 hours. An expiry just past the deadline would therefore be a signed transfer that stays valid for up to a day. Today a signed payment is valid for 60 seconds at most, and the settlement logic depends on that: when a seller's reply is lost, the purchase stays unresolved, holding its reservation, until the signature has expired.

## Considered Options

- **The event carries everything except the expiry; the signer sets it, at most five minutes ahead (chosen).**
- **ADR 0084 as written: the event carries the whole payment, valid until just past the deadline.** Rejected: signatures valid for minutes to a day, and a lost reply would hold a reservation for as long.
- **The owner fetches a fresh 60-second payment at confirm time.** Rejected: a host app would need an extra call before it can sign, and a minute is tight for a person approving in a wallet.

## Decision

**What the owner is given**
- For an owner-held wallet, the `purchase.awaiting_confirmation` event carries a `payment` object: the wallet address, the payee, the amount in the token's units, the one-time number (derived from the purchase ID, as for every wallet payment), the token contract, the chain ID, the signing domain's name and version, and the longest expiry allowed (300 seconds ahead).
- `GET /v1/purchases/{id}/payment` returns the same payment as typed data ready to sign, with an expiry five minutes ahead. The built-in pages use it (ADR 0101). It answers only for a waiting purchase of an owner-held wallet.

**The confirm call**
- For an owner-held wallet the confirm call carries `valid_before` (the expiry, in seconds since 1970) and `signature`. For other wallets the call has no body, as before.
- Before the purchase leaves `awaiting_confirmation`, the gateway checks that the expiry is at least 30 seconds and at most 300 seconds ahead, and that the signature recovers to the wallet's address over exactly the stored payee, the reserved amount, the purchase's one-time number and that expiry. A failure is `422 signature_invalid`, and the purchase keeps waiting.
- An accepted signature is sealed with the purchase's resume state. It is never returned by a read and never logged.

**The payment**
- After the confirm, the gateway reads the seller's offer again, as it does for every confirmed purchase. A changed amount or payee declines as `seller_terms_changed`. Otherwise the stored signature is sent; nothing is signed by the gateway.
- If the expiry has passed by then, the purchase is declined with a retryable reason and the reservation is released.
- The 60-second cap stays for signatures the gateway or a provider makes. Settlement already waits on each payment's own stored expiry, so a five-minute signature needs no change there.

New safety property **P9: a payment from an owner-held wallet is sent only with the owner's signature over exactly the reserved amount, the payee and the purchase's one-time number.** P7 and P8 apply unchanged.

## Consequences

- A host app can sign straight from the event, choosing the expiry itself. The event's `payment` fields and the confirm body are public API.
- A signature pays once at most, by the one-time number, whichever expiry it carries.
- When a seller's reply is lost, an owner-signed purchase can stay unresolved for up to five minutes, against one minute for the other kinds.
- A seller that refuses a payment valid for longer than its own stated timeout would decline these purchases. The sample seller does not; other sellers are not verified.
- Twenty confirms at once still end with one winner: the signature check runs first, then the same compare-and-set as before.
