---
status: accepted
---

# Agent loop speed: Docker once per stream, no minor-only fix cycles, opt-in task briefs

Decided by Denton, 2026-12-06, for all three repositories after an audit of the two sprint runs of 2026-12-05 and 2026-12-06. The full record (context, figures, options) is drizzle ADR 0068; this ADR records what applies here.

## Context

Gates and fix agents ran full Docker suites the prompts said to leave to the end of the stream, Minor and Nit findings alone started most fix cycles, and Go's default 10-minute test timeout equals the agent shell's cap, so a hung test was cut off before Go could print where it hung.

## Considered Options

The options are in drizzle ADR 0068: a prompt rewrite or a hook for the Docker rule (hook chosen), fixing all, some or no Minor findings (only inside a Blocker or Major cycle chosen), keeping or dropping briefs (stream brief kept, task brief opt-in), and list order or parallel lanes for tasks (lanes chosen).

## Decision

- Full Docker suites (`make up`, `make test-int`, `make test-e2e`) run once per stream, at its end; the local guard hook denies them unless the command starts with `DOCKER_PASS=1`. Per task, agents run lint, unit tests and the integration tests they touched, by name.
- Only Blocker and Major findings start a fix cycle; Minor and Nit findings become PR follow-ups.
- A task brief is written only when the task opts in.
- `make test` and `make test-int` pass `-timeout $(TEST_TIMEOUT)` (default `5m`), so a hang fails inside Go with a stack trace.

## Consequences

The Makefile change is the only committed part; the hook and `CLAUDE.md` are local (ADR 0003). A regression that only a full suite catches surfaces at the end of the stream, not at the task's gate.
