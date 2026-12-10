---
status: accepted
---

# The owner's checkout profile, sent to the shop by the gateway

Decided with Denton in the sprint-8 plan (one profile per owner, sent by the gateway, no profile means no goods, plain columns); the details below were picked by Claude on Denton's delegation, 2026-12-09. Amends [ADR 0017](0017-one-small-set-of-decline-reasons.md) with a twelfth reason. Builds on [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md), [ADR 0026](0026-stored-replies-are-kept-24-hours.md), [ADR 0036](0036-card-checkout-one-open-purchase-per-session.md) and [ADR 0041](0041-activity-log-insert-only-and-polled-live.md).

## Context

Shop3 now ships goods to an address, and a checkout session that holds goods stays `not_ready_for_payment` until it has one. Shop3 refuses an NFT in a checkout session, because NFTs are bought over x402, so every session `pay_checkout` can pay holds goods. ACP line items carry no goods-or-digital flag.

The model must never supply an address, as it never supplies a payee or an amount. Before this change, the gateway refused any session that was not ready, so every goods purchase ended `seller_error`.

The plan named the fields after ACP 2025-09-29 (`fulfillment_address`). Shop3 follows ACP 2026-04-17. Its update request, `POST /checkout_sessions/{id}` with `Idempotency-Key` and `API-Version`, takes any mix of these:
- `line_items`;
- `buyer`: `full_name` and `phone_number` are optional, and `email` is required;
- `fulfillment_details.address`: `name`, `line_one`, `line_two` (optional), `city`, `state`, `postal_code` and `country`.

Its reply is the session, with neither the buyer nor the address echoed. Every field is trimmed and must be plain text with no control character. The limits are 100 characters, a postal code 20, a phone 32 and an email 254. The country is two capital letters after upper-casing.

## Considered Options

- **Which sessions need a profile.**
  - **Every card checkout (chosen).**
  - Detecting goods from the line items: rejected, because Shop3's line items carry no kind.
  - Detecting goods from the address-missing message: rejected, because a ready session may already hold an address the model set through Shop3's own MCP `update_checkout_session`, and that address would go through.
- **When the profile is sent.**
  - **After the reservation (chosen).**
  - Before it, right after the first session read: rejected, because the owner's personal data would reach a host the owner never allowed, or be sent for a frozen agent, before the rules decline.
- **The update's Idempotency-Key.**
  - **The purchase ID (chosen).**
  - A key derived from the session's attempt key: rejected. A refusal before the reservation writes no row, so the next call reuses that key. After the owner edits the profile, Shop3 would answer 422 on every retry.
- **Where the profile lives.**
  - **One per owner, in Allowance (chosen).**
  - Per agent, or in Drizzle: not taken.
- **Storage.**
  - **Plain columns (chosen).** This is testnet.
  - Encryption at rest: not taken for now.

## Decision

1. **The field mapping.**
   - The profile's name goes in both `buyer.full_name` and `address.name`, and its region goes in `address.state`.
   - Email maps to `buyer.email` and phone to `buyer.phone_number`.
   - An empty phone or line two is left out of the body, never sent as `""`.
2. **Every card checkout counts as goods.** The gateway requires a complete profile and sends it on every `pay_checkout`, even when the session already reads `ready_for_payment`, so an address set by the model is always overwritten.
3. **The order inside `Checkout`:**
   1. The attempt walk and the replay wait.
   2. The descriptor. `GET /v1/merchant` is cached for an hour, so it may already have run before the profile gate.
   3. The card link, so a missing card is still `no_funding_source` first.
   4. **The profile gate.** An incomplete profile returns `profile_incomplete` with no row, and with no session read, update, token, card open or complete.
   5. **A relaxed session read.** It runs the same checks as before, but accepts `not_ready_for_payment` as well as `ready_for_payment`. Every other status is refused as before.
   6. The provider check, the reservation, the reservation-amount check and the merchant check.
   7. **The update** with the buyer and the address. A refusal releases the purchase with its reason. A caller who left leaves the purchase reserved for the reconciler.
   8. **A strict re-read**, which must be `ready_for_payment`. A total, handler, merchant or provider that differs from step 5 is `payment_mismatch`, released.
   9. The card, the token, complete and settlement, unchanged.
4. **The update's Idempotency-Key is the purchase ID**, like the token and complete calls. Each attempt is a new purchase, so a profile edited between attempts never reuses a key with another body.
5. **Required and optional fields.**
   - Required: name, email, line one, city, region, postal code and country.
   - Optional: phone and line two.
   - These match Shop3's requirements.
6. **`PUT /v1/profile` replaces the whole profile and may store a partial one.**
   - A missing or empty field is stored empty.
   - Each non-empty field is checked against Shop3's limits, so a profile the gateway calls complete never gets a 400 from the shop.
   - The reply carries `complete` and `missing`.
   - `GET` with nothing saved answers every field empty, `complete: false`, and all seven required fields missing.
7. **The checks live in one place, `owners.Profile.Clean`.**
   - The REST route answers `400 invalid_request` with a fixed message.
   - The Profile page runs the same check before it calls the API, so its sentence can name the field.
8. **`profile_incomplete` is the twelfth reason, and it is not retryable**, because the owner has to act. Its message names the missing fields by the gateway's own names and never carries shop text. This amends ADR 0017's "no twelfth reason".
9. **What the model sees.** `get_budget` adds `profile: {on_file, ships_to}`. `on_file` means complete, the state in which goods can be bought, and `ships_to` is `"<city>, <region>"`, shown only then. The activity log's redaction also drops `line_one`, `line_two`, `postal_code`, `phone`, `phone_number` and `email`. City, region, state and country stay, and so do a wallet `address` and a product `name`.
10. **Known limit.** The model holds Shop3's own MCP tools, so it could set another address between the gateway's update and complete. The total is still bound by the token. Shop3 never echoes the address, so the gateway cannot check it. The follow-up belongs to Shop3: lock the address at complete, or echo a hash of it.

## Consequences

- An owner with no complete profile cannot buy goods by card. The agent page says so and links to the Profile page, and the decline names the missing fields. NFT purchases over `pay_x402` are unaffected.
- The profile is stored in plain columns, with the country checked by the table. A database dump shows it.
- A stored reply of `PUT /v1/profile` holds the profile for 24 hours, sealed like every stored reply (ADR 0026).
- The update body and Shop3's reply to it are never logged or stored. A refusal logs the purchase ID and the HTTP status only.
- A session that stays not ready after the update, for this or any other reason, is now a recorded `seller_error` decline with a released reservation. It used to be unrecorded, so it now also counts in the agent page's Today declined figure.
- Each card checkout makes one more call to the shop (the update) and reads the session twice.
- The scripted runner gives every scenario owner a made-up complete profile, so the card scenarios run against a Shop3 that requires an address.
