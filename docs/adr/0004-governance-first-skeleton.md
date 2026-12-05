---
status: accepted
---

# Public repository, governance files first

The first commit holds only the rules and the licence: `README.md`, `AGENTS.md`, `LICENSE`, `go.mod`, the editor and git attribute files, and the ADRs. There is no CI workflow, Makefile, Compose stack or `cmd/` folder yet. Each of those arrives with the build step that needs it, as its own pull request with its own ADR where it adds a dependency or a service.

## Considered Options

- **Governance files and `go.mod` only:** chosen. Keeps one build step per pull request, as in `drizzle-and-pour`.
- **Also a Makefile, Compose stack and CI:** CI would be green from the first commit, but that is the first build step itself, landing outside the one-task-per-PR rule.
- **README, licence and `.gitignore` only:** fastest, but agents would have no rules here and the ADR habit would start late.

## Consequences

Until the first Go package lands, `go build ./...` warns that it matched no packages and `go vet ./...` exits with an error, so the first build step must add the CI workflow and the `make` targets together with its first code, and may not rely on them existing.
