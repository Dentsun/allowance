---
status: accepted
---

# CI runs only on release pull requests

Decided by Denton, 2026-12-04. The same rule holds in `drizzle-and-pour` (its ADR 0026).

Superseded in part by [ADR 0066](0066-ci-fast-job-on-dev-docker-jobs-on-main.md): CI now also runs a fast job on pull requests into `dev`. The text below is the original decision.

This is a solo project that will never run in production. Every task runs `make lint`, `make test`, `make test-int` and `make test-e2e` locally before its pull request into `dev`, and the task loop's reviewers read that output. The CI workflow runs the same suite only on pull requests into `main`, which are the release pull requests from `dev`, and can be started by hand. The combined smoke test, `make smoke`, starts the real stacks of all three repositories and is run by hand before a release.

## Considered Options

- **Release pull requests only (chosen).** No CI waits on `dev`, and a release still cannot reach `main` without a green run.
- **Every pull request and every push to `dev`.** Catches a break that a local run missed sooner. Rejected: it repeats checks the task loop already ran.
- **A scheduled (nightly) run of the combined stack.** Rejected: nobody watches a nightly result on a solo project; `make smoke` before a release covers it.

## Consequences

- A break that slips past the local checks surfaces at the next release pull request, which then holds several merges to search through.
- Nothing in CI runs against the other two repositories; the combined path is only as fresh as the last `make smoke`.
