---
status: accepted
---

# Foundry runs from a pinned image; templ is pinned in ./bin

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

Allowance needs Foundry, the Solidity toolkit: `forge` builds and tests the contracts, `anvil` runs the local chain, and `cast` reads and calls contracts by hand. It also needs `templ`, which turns `.templ` page templates into Go code. Neither is installed on the development machine.

- Foundry runs from `ghcr.io/foundry-rs/foundry:v1.10.1`, the image and tag Drizzle and Pour already use for Anvil. Compose runs `anvil` from it; the Makefile runs `forge` and `cast` through `docker run` with the repo mounted. The tag is pinned and bumped by hand.
- `templ` is installed by `make tools` into `./bin` at a version kept at the top of the Makefile (`go install`), like Drizzle and Pour's other Go tools. Generated `*_templ.go` files are committed and checked by `make check-gen`.
- Solidity libraries (`forge-std`) are added with `forge install` at a pinned tag in the task that first needs them, with that task's dependency ADR.

## Considered Options

- **Pinned image and `./bin` (chosen).** Nothing installed globally, one Foundry version across the three repos, and the combined setup can share one Anvil.
- **Install Foundry locally (`foundryup`).** Faster commands, but every machine and CI drifts to its own version, and it is a tool install. Rejected.
- **`go tool` directive for templ.** Tool dependencies join the module's version resolution and can conflict with its libraries; Drizzle and Pour rejected it for the same reason. Rejected.

## Consequences

- `forge` commands start a container, so they take a second longer.
- CI pulls the same image, so local and CI runs match.
