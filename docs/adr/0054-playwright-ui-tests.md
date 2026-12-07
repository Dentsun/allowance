---
status: accepted
---

# Playwright UI tests

Decided by Denton, 2026-12-07: browser tests that he can watch in VS Code. The layout, the exact version pin and the run rules were picked by Claude and approved by Denton on the same day. Builds on [ADR 0006](0006-ci-runs-only-on-release-pull-requests.md) and [ADR 0020](0020-api-cli-and-plain-pages.md).

## Context

The gateway's tests drive the API and the pages over HTTP, so a page that breaks in a real browser can still pass them. The things a browser run can catch are a page that logs a console error, a Content-Security-Policy violation, a form that moves money twice on a double click, and a key that stays on screen after a reload. Denton wants to watch these runs, so they should also work headed from VS Code.

## Decision

- **`@playwright/test` 1.65.2, an exact pin,** in `e2e/ui/` with its own `package.json` and lockfile. `engines.node` is `>=22`, and the suite is developed on Node 24. The Go repository root gets no Node tooling.
- **One Chromium project against the running Compose stack,** at the URL in `ALLOWANCE_UI_URL` (default `http://127.0.0.1:8081`). The suite starts no server; the stack is started by Docker.
- **Allowance tests its own pages only.** The purchase that crosses into Shop3 is tested in Shop3's repository.
- **Headed runs from VS Code** through the Playwright extension (`ms-playwright.playwright`). The `test-ui-headed` target sets `PW_HEADED=1`; headless is the default.
- **No `playwright install` in any script or make target.** The Chromium build for 1.65.2 is installed by hand on the developer machine. A missing browser is a plain failure, not an install.
- **Traces, video and screenshots are off.** An agent key is shown once on a page, and an artifact of that page would keep it on disk. A failed matcher also writes the page's text to `error-context.md`, so `preserveOutput: 'never'` deletes each test's output folder after the test. The `test-results/` and `playwright-report/` folders are git-ignored.
- **Each test is a client of the running stack.** No test mocks the gateway.

## Considered Options

- **Playwright under `e2e/ui/` with its own `package.json` (chosen)** against **a root `package.json` (rejected).** The Go repository would gain Node tooling it does not otherwise need.
- **Traces or screenshots on failure (rejected).** Both would write the agent key shown on the agent page to disk.
- **Installing the browser from the test script (rejected).** A test run would download software without a step the developer chose.

## Consequences

- Running the suite needs Node 24 and the Chromium build for 1.65.2 on the machine.
- The suite runs by hand against the stack in the Docker pass before a release; CI runs only on release pull requests (ADR 0006).
- A UI failure leaves no trace or video behind. The failing test's name and its error are the record, so a failure is reproduced by running it headed.
