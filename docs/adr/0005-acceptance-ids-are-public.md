---
status: accepted
---

# Acceptance scenario and safety property IDs are public

Decided by Denton, 2026-12-04. Amends [ADR 0002](0002-design-spec-stays-private.md).

`docs/acceptance.md` publishes the acceptance scenarios and the safety properties from the private spec, so issues, pull requests and test names can cite them. Their IDs (`B` for scenarios, `P` for safety properties) may appear in committed files. Every other spec ID, and the spec's section numbers, stay private as ADR 0002 says.

This repository owns scenarios B4 to B21 (B10 to B21 use all three repositories together). Shop3 uses B1 to B3 and S3-1, so a `B` ID names one scenario across both. `P` IDs are per repository.

## Considered Options

- **Publish the acceptance criteria only (chosen).** Coding agents and reviewers work from issues and committed files, and "done" has to be checkable there. The rest of the spec is still a working document.
- **Publish the whole spec.** Every reference resolves, but the working document becomes public before it settles. Rejected for now; ADR 0002 already says how to reverse it.
- **Keep everything private and restate each criterion in its issue.** Nothing new is public, but each criterion is copied into many places that drift apart. Rejected.

## Consequences

- When a scenario or property changes, `docs/acceptance.md` changes in the same pull request as the private spec edit, and the test that proves it is renamed if needed.
- Never weaken, skip or delete a test that proves a `P` property.
