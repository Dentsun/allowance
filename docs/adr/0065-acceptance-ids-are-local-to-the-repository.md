---
status: accepted
---

# Acceptance scenario IDs are local to the repository

Picked by Claude under Denton's delegation (2026-12-07). Amends [ADR 0005](0005-acceptance-ids-are-public.md): its line on Shop3's IDs and its rule that a `B` ID names one scenario across Allowance and Shop3.

## Context

ADR 0005 gave this repository scenarios B4 to B21, gave Shop3 B1 to B3 and S3-1, and said a `B` ID names one scenario across both. Shop3 later added its Bag page and cross-app journey to its own `docs/acceptance.md` as B4 and B5 (Shop3 ADR 0044). This repository's B4 and B5 are different scenarios, so the same ID now names two things.

## Considered Options

- **`B` IDs are local to each repository (chosen).** This is already how ADR numbers and `P` IDs work. Nothing is renamed.
- **Have Shop3 rename its B4 and B5.** Every ID would be unique, but Shop3's rows are pinned by a test and cited in its demo script, and the gain is small while each repository reads its own `docs/acceptance.md`.

## Decision

- A `B` or `P` ID is defined by the `docs/acceptance.md` of the repository that cites it. This repository owns B4 to B21.
- Outside this repository, cite a scenario with the repository's name: "Allowance B4".

## Consequences

- Allowance B4 and B5 are not Shop3's B4 and B5. A document that speaks about both repositories must say which it means.
- A rename to unique IDs stays possible later.
