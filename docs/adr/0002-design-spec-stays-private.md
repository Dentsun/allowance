---
status: accepted
---

# The design spec stays private

The v1 spec lives in `docs/allowance_spec.md`, which `.gitignore` keeps out of git, as in `drizzle-and-pour` (its ADR 0003). Committed files must stand alone: they never cite the spec's section numbers or its decision, requirement and scenario IDs. `AGENTS.md`, the ADRs and the component READMEs are the public record.

## Considered Options

- **Commit the spec:** every reference resolves, and the spec and code change in the same pull request. Not chosen yet: the spec is still a working document.
- **Keep it private and keep committed files self-contained:** chosen.

## Consequences

When the code must differ from the design, the pull request updates the ADR or README it contradicts, and the private spec is updated separately, so the two can drift. This is reversible: removing one line from `.gitignore` publishes the spec, and a later ADR would supersede this one.
