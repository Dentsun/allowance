---
status: accepted
---

# Search before writing a helper, and mark generated code

Picked by Claude on Denton's direction after a codebase-size review of this repo and drizzle-and-pour (drizzle ADR 0052), 2026-12-05.

## Context

In drizzle-and-pour five service test harnesses were copied from one another, because each task agent saw only its own task and a brief said "copied from". This repo has almost no duplication today (an 8-line-window scan found under 0.5% in production code and under 2% in tests), so no refactor is needed here; the gap is that nothing tells an agent to look first. Separately, generated Go (sqlc, oapi-codegen, templ) sits in the same packages as hand-written code and shows up in diffs and searches as if it were.

## Considered Options

- **A rule in `AGENTS.md`:** chosen. One line, read by every agent.
- **A duplicate-code linter:** left out for now. It is noisy on table-style code and needs tuning; revisit if the rule is not enough.
- **Hide or stop committing generated code:** rejected. Agents need the exact generated type and field names, and a checkout would need the toolchain before it compiles.
- **Mark generated code `linguist-generated`:** chosen. GitHub folds it in diffs; the files stay committed and readable, and their `Code generated ... DO NOT EDIT.` header already tells agents not to edit them.

## Decision

`AGENTS.md` rule 7: search the repo for an existing helper, harness or fake before writing one; a second copy goes into a shared package with the differences as parameters. `.gitattributes` marks generated files.

## Consequences

No code changes. A reviewer can point at rule 7 when a copy appears.
