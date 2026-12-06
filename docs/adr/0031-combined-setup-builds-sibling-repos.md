---
status: accepted
---

# The combined setup builds the sibling repos from this repo's Compose

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-05. Extends [ADR 0007](0007-combined-scenarios-check-twice.md) and [ADR 0010](0010-local-ports.md).

## Context

The all-three scenarios need this gateway, Shop3 and Drizzle and Pour running together, with agents paying Shop3 from a wallet and from a card. Drizzle's full stack (Postgres, Kafka, Temporal and its services) is the heaviest part, and the combined run has to fit the 12 GB memory budget on one machine. Two chains, or two copies of the stablecoin, would make "USDC left the wallet" unprovable.

## Decision

- **One Compose setup in this repo** builds `../shop3` and `../drizzle-and-pour` from the sibling folders. The three repos are checked out side by side.
- **One Anvil and one token.** The chain is this repo's Anvil and the token is this repo's `MockUSDC`. Shop3 deploys only `ShopNFT`, pointed at that token.
- **Drizzle's chain stack stays off** until its own on-chain work lands. Its card and ledger services run.
- **Drizzle accounts are funded with `drizzlectl`**, its operator command, before the scenarios run.

## Considered Options

- **Build the sibling folders from this repo (chosen).** One command, always the current code of both, no registry or release step.
- **Each repo ships its own Compose and the user joins them.** Rejected: the shared network, Anvil and token addresses would be wired by hand, and they drift.
- **Published images or git submodules.** Rejected: a publish step before every cross-repo change, and a pinned copy can lag the code it should test.
- **Two Anvils, or Shop3's own token.** Rejected: payments would cross two chains, and no one transfer would show a wallet paying the shop.
- **Start Drizzle's chain stack now.** Rejected: more memory and moving parts for a path no scenario here uses.
- **Fund Drizzle by writing to its database.** Rejected: it bypasses the ledger, and an operator adjustment is a ledger entry, so the trial balance can still be checked.

## Consequences

- Running it needs the sibling folders at those paths. A fresh clone of this repo alone cannot.
- It is run by hand before a release (ADR 0006, ADR 0007), never in CI. Memory is checked when it is first built.
- Drizzle's on-chain side is not exercised here.
- A change in the sibling repos' Dockerfiles or ports can break this setup, and the owner of that change finds out here.
- The combined run picks its own host ports (ADR 0010).

## Revisit if

The sibling layout is a problem (CI, other contributors), memory does not fit, or the scenarios need Drizzle's chain side.
