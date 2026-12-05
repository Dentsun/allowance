---
status: accepted
---

# The all-three scenarios are checked twice: against fakes in every task, for real before a release

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

Scenarios B10 to B21 use this gateway, Shop3 and Drizzle and Pour together. Many of their pass conditions can only be seen in Drizzle and Pour, for example a hold on an agent's sub-account or a zero trial balance. Shop3's mock acquirer can't see them: it approves or declines by which test card it is given.

Each of these scenarios therefore has two pass conditions in `docs/acceptance.md`:

- **In every task** (`make test-e2e`): against the fake issuer and Shop3's mock acquirer. The fake issuer gives each agent the Shop3 test card for the outcome the scenario needs (approve, or decline with 51, 57, 61 or 62, or time out). The check proves the gateway's own behaviour: the reason it returns, the retry flag, its own records, and that nothing is paid when it shouldn't be.
- **In `make smoke`** (by hand before a release): against the real stacks of all three repositories. The check is the full condition, including Drizzle and Pour's holds, trial balance and traces.

A scenario with nothing meaningful to check against fakes (a trace through the card network, clearing) is marked smoke only.

## Considered Options

- **Two pass conditions per scenario (chosen).** The gateway's logic is tested in every task and the real wiring before each release, without copying Drizzle and Pour into this repository.
- **Smoke only.** Simplest, but the card path would only be proven end to end when someone remembers to run the smoke test.
- **A fake issuer with its own balances and card rules.** More full checks in every task, but it re-implements part of Drizzle and Pour here, and the copy drifts from the real one.

## Consequences

- A fake check passing doesn't prove that Drizzle and Pour produced a given decline code, only that the gateway handles it. `make smoke` is the proof, so it runs before every release.
- The fake issuer's test-card table must match Shop3's seeded test cards.
