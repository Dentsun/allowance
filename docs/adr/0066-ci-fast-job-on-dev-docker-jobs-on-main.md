---
status: accepted
---

# CI: the fast job runs on pull requests into dev, the Docker jobs on main and by hand

Picked by Claude on Denton's delegation, confirmed by Denton with the sprint-6 plan, 2026-12-07. Supersedes [ADR 0006](0006-ci-runs-only-on-release-pull-requests.md)'s CI rule (the rest of that ADR, including `make smoke` by hand, stands).

## Context

ADR 0006 ran CI only on release pull requests into `main`. Since then every task has landed through a pull request into `dev` with its checks run locally, and the stream-end Docker pass (ADR 0039) is the lead's. A break that the local run missed shows up only at the release pull request, which then holds a whole sprint of merges to search through. The fast checks (`check-gen`, `lint`, `test`) take a few minutes and need no Docker; the Docker suites (`integration`, `e2e`) are slow and are already run on the tip at the end of each stream.

## Considered Options

- **Fast job on `dev` and `main`, Docker jobs on `main` and on `workflow_dispatch` (chosen).** A bad pull request into `dev` is caught in minutes and the Docker cost stays at one run per release.
- **Everything on every pull request.** Rejected: it repeats the Docker pass the lead already runs per stream, for every task.
- **Keep ADR 0006.** Rejected: the cheap checks can run earlier at no real cost.

## Decision

- `.github/workflows/ci.yml` triggers on `pull_request` into `dev` and `main`, and on `workflow_dispatch`.
- The `lint` job (`check-gen`, `lint`) and the `test` job run on every one of those triggers.
- The `integration` and `e2e` jobs run only when the pull request's base is `main` or the run is a dispatch.
- Every task still runs `make lint`, `make test` and its focused integration tests locally; the full Docker suites still run once per stream, prefixed `DOCKER_PASS=1`.

## Consequences

- A pull request into `dev` shows a green or red fast job before it merges.
- A dispatch can run only once the workflow file is on `main`: GitHub offers the manual run only for a workflow that exists on the default branch. Until the first release merge, the Docker jobs run only on a release pull request.
- A test (`test/ci/workflow_test.go`) parses the workflow and keeps the two conditions from drifting.
