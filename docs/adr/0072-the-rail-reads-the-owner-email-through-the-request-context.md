---
status: accepted
---

# The rail reads the owner's email through the request context

Picked by Claude on Denton's delegation, 2026-12-09. Builds on [ADR 0020](0020-api-cli-and-plain-pages.md) and [ADR 0052](0052-the-design-system.md).

## Context

The rail shows the signed-in owner's email above Log out. The email comes from `GET /v1/owners/me`, called in process like every other page call. The rail is in the shared layout, which every signed-in page renders, and the layout takes only a title, a signed-in flag and the active entry. The read must happen once per page render, and a failed read must leave the email out without failing the page.

## Considered Options

- **A lazy reader in the request context (chosen).** The page middleware puts an empty viewer in the context. `session`, which every signed-in handler already calls, fills it with a function that reads the owner with the session's own token. The layout calls it when the rail renders.
- **An `Email` field on every page type and a layout parameter.** Rejected: five page types, the not-found and trouble pages and every handler that builds one would each carry and fill it, so each future page has to remember to read it.
- **Reading the email inside `session`.** Rejected: `session` runs on every form post too, and on pages that redirect, so most of its reads would never be shown.

## Decision

- `secure` stores a `*viewer` in the request context; `session` sets its `email` function once the token is valid.
- The layout shows the email when `viewerEmail(ctx)` is not empty. A page that renders no rail (log-in, sign-up) or no session never reads the owner.
- Any failure of the read (a non-200, an undecodable body) gives the empty string. The page renders without the email.

## Consequences

- Handlers and page types are unchanged; a new signed-in page gets the email by using the layout.
- The read is a sequential in-process call during rendering, so it adds to the page's time by one cheap owner lookup.
- The context carries a mutable holder. It is safe because `session` writes it before any goroutine starts, and the layout reads it on the handler goroutine after the page's fanned-out reads have finished (`wg.Wait()`); no fanned-out read renders the layout. A test that renders a view without the middleware gets no email.
