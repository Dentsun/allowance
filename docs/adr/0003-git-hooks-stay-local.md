---
status: accepted
---

# Git hooks and agent setup stay local

The lefthook config (a gitleaks scan before each commit, and a block on pushes to `main`), its scripts, and the Claude Code setup (`.claude/`, `CLAUDE.md`, session notes and plan files) are copied from `drizzle-and-pour` and kept out of the repository, as in its ADR 0004.

## Considered Options

- **Commit the hooks and setup:** every clone gets the secret scan and the `main` guard after `lefthook install`.
- **Keep them local:** chosen. The repository holds the application only.

## Consequences

A fresh clone has no secret scan and no push guard until the files are copied in by hand. Nothing in the repository enforces either rule, so another machine or contributor relies on review alone.
