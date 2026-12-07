---
status: accepted
---

# The agent page: a balances route, a cookie-carried live stream, and a form-size cap on its own routes

Picked by Claude within [ADR 0020](0020-api-cli-and-plain-pages.md), [ADR 0041](0041-activity-log-insert-only-and-polled-live.md) and [ADR 0048](0048-two-balances-one-read-five-second-bound.md), 2026-12-06. No decision was reopened.

## Context

`/agents/{id}` shows both balances, the rules, freeze and rotate, a task form, the live activity log and the purchases with the reason for each decline. Three things the pages cannot already do: the REST API had no balance route; `EventSource` cannot send an `Authorization` header, and the activity stream behind the owner token needs one; and page forms had only Go's default 10 MB limit before the API's 1 MiB cap.

## Decision

- **Balances through the API.** `GET /v1/agents/{id}/balances` returns the wallet (`available`, `reserved`, `currency`) and the card (`connected`, `status`, `available`, `held`) from the one `budget.Reader` that `get_budget` uses; the gateway builds it once and gives it to both. It is owner-scoped by the `/v1/agents/{id}` prefix rule, so another owner's agent is a 404. A card that cannot be read shows `status: "unavailable"` and the wallet part answers; a wallet that cannot be read in the 5-second bound is `503` with the new reason `balance_unavailable`. The page shows "could not be read" for the balances and still renders the rest. The route leaves out the `pays` label that `get_budget` shows: that label is a fixed phrase that follows from `connected` (a connected card pays any card checkout, the wallet pays USDC sellers), so the page infers it from the status and says "card payments are off" when the link is not active.
- **The live log is a cookie-to-bearer pass-through.** `GET /agents/{id}/activity/stream` takes the session cookie's token, puts it in a new request's `Authorization` header, forwards only the `after` query and `Last-Event-ID`, and calls the API's own stream handler with the real response writer, so each event is flushed to the browser as the API sends it. With no cookie it answers `401`, never a redirect, so `EventSource` does not follow a login page. The token is not renewed here: a tab left open does not keep a session alive, and the stream ends with the 15-minute token (the log then says to reload). The page renders the newest activity row's ID (or the nil UUID for an empty log) into the list as the stream's start, so rows written between the render and the connection are not lost.
- **`activity.js` under the strict CSP.** One static file, no inline script, no new dependency, no htmx SSE extension. It reads the stream URL from a `data-` attribute and builds each row with `textContent`, because tool output can hold seller text. The page's content has `hx-boost="false"` and the list links into it do too: the layout turns htmx script tags off, so a boosted swap would never run the script. The script closes its stream when its list leaves the document or on `pagehide`, since a boosted header link can still swap the page out.
- **A 64 KiB cap on this page's POST routes only** (a page-backlog item, applied here only). The routes are freeze, rotate, rules, give task and stop; each parses its form through a `MaxBytesReader` and answers `413` on overflow instead of reading an empty field. The sign-up, log-in, agents and connections routes keep Go's default, to be handled with the rest of the page backlog.
- **Forms are single requests.** Every form on the page carries its own hidden `Idempotency-Key`, new for each render, so a form pressed twice replays and two forms never share a key. A rotate's reply shows the new key once with the history cache off, exactly as a create does.
- **Decline detail** is read from the purchase's `rule`, `subject` and `values` and put in a sentence ("over the per-purchase cap of 40.00") plus the numbers the rule compared. The raw `detail` column is not shown.

## Considered Options

- **A balances route (chosen)** against **giving `web.Deps` the reader.** The route keeps the pages a thin client of the API (ADR 0020), gives REST users the same read, and puts owner scoping in one place.
- **A cookie-reading stream route (chosen)** against **a page-side `fetch` with a bearer.** The token is in an `HttpOnly` cookie that script cannot read, and keeping it there is the point of ADR 0020.
- **Renewing the cookie on every stream connect** against **leaving it.** Renewal would let one open tab hold a session for 12 hours.
- **The htmx SSE extension** against **a 30-line script.** The extension is a new dependency for what `EventSource` does natively.

## Consequences

- The detail page reads the agent, then the balances, tasks, activity and purchases together; a hung chain costs the page up to 5 seconds, not more.
- A watcher who stays on the page for more than 15 minutes without another page request sees the stream stop and must reload.
- Activity and purchase rows are the newest 50 and 20; there is no paging yet.
- The page cannot edit blocked categories, and saving the rules form replaces the allowed sellers.
