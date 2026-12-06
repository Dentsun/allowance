---
status: accepted
---

# Checkout follows ACP 2026-04-17, as Shop3 built it

Checked by Claude and confirmed by Denton, 2026-12-05.

## Context

The agentic commerce protocol (ACP) is the checkout API a seller exposes: create a session, read it, complete it with a payment. The design notes for this repo describe the 2025-09-29 version. Shop3, the seller this gateway pays in every scenario, was built against 2026-04-17. On 2026-12-05 2026-04-17 was the latest stable release.

## Decision

- **The card path speaks ACP 2026-04-17.** The gateway reads the provider from `handlers[0].psp`, the merchant from `config.merchant_id`, and the amount from the entry of `totals` whose type is `total`. It completes the session with `payment_data{handler_id, instrument}`.
- **The version header comes from the seller's descriptor** (`API-Version`), not from a constant in the gateway.
- **One version only.** The older field names in the design notes are corrected when the card-payment task is built.

## Considered Options

- **Follow the latest stable release (chosen).** It is the version Shop3 serves, so the scenarios test the real thing, and it is the one a new seller would adopt.
- **Follow 2025-09-29.** Rejected: Shop3 would need an older mode only for this repo, and the version is already superseded.
- **Support both.** Rejected: two sets of field names and two test matrices for a protocol with no seller on the old one.
- **Follow a draft or later version.** Rejected: nothing stable to test against.

## Consequences

- A seller that serves only another version is not supported in this release.
- A new stable ACP release is a new decision, not an edit of this one.
- Drizzle and Shop3 keep their own contract copies; this ADR does not change them.

## Revisit if

A newer ACP version becomes stable, or a seller worth supporting serves only an older one.
