---
status: accepted
---

# The README is a product page; the reference moves to `docs/`

Decided by Denton, 2026-12-10.

## Context

The README had grown to about 320 lines. Part of it argued why the project is technically interesting, and most of it was reference: the REST route table, the MCP tool table, the settings, the runner and the issuer interface, the checks, Kubernetes and the repository rules. A reader who wanted to know what Allowance is, how it works and how to start it had to read past all of that. A test, `TestDemoDoc_CommandsExist`, also reads the README's `## Hosted demo` section for the make targets it names.

## Considered Options

- **Reference moved to `docs/` (chosen).** The README holds what it is, what it can do today, how it works in three diagrams, a quick start, the ecosystem and links. `docs/reference.md` holds the payment flows, REST API, MCP tools, settings, tasks, runner and issuer interface. `docs/development.md` holds the local stack, checks and tests, testnet by hand, the hosted demo, Kubernetes and the repository rules.
- **Collapsible sections in the README.** Rejected: the page stays long, the sections do not link well and the reference is still in the way.
- **Trim the reference hard.** Rejected: the tables are accurate and used, and deleting them loses what the tests and the ADRs point at.

## Decision

- The README is a product page with a testnet-and-local disclaimer under the tagline. It says what exists today and does not argue the project's merit.
- Reference material moves to `docs/reference.md` and `docs/development.md` without losing content. The "Why it is technically interesting" bullets become "Design notes" in the reference, without the framing.
- The README keeps a short `## Hosted demo` section that says hosting is the next phase and names the rehearsal targets, so the existing test keeps checking the make targets it names. The full hosted-demo text is in `docs/development.md`.
- Links to the README's old tool table and hosted-demo section in `docs/clients.md`, `docs/demo.md` and `DECISIONS_AND_ARCHITECTURE.md` point at the new files.

## Consequences

- The README is short and stays true by linking to the reference instead of repeating it. A change to a route, a tool or a setting edits `docs/reference.md`, not the README.
- The payment flows appear twice: trimmed in the README, in full in the reference. A change to the call order updates both.
- External links to old README anchors (`#rest-api`, `#the-gateways-settings`) no longer resolve. None exist in this repository.
