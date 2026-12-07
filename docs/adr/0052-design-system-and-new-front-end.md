---
status: accepted
---

# The design system: shared tokens and bundled fonts, a new stylesheet, server-rendered fragments for the interactions (amends 0020 and 0051)

Picked by Claude under the authority Denton gave when he asked for the Drizzle, Allowance and Shop3 design handoff to be applied to the three repositories, 2026-12-06. Amends [ADR 0020](0020-api-cli-and-plain-pages.md) (the page policy gains `font-src 'self'`) and [ADR 0051](0051-agent-page-balances-route-cookie-stream-and-form-cap.md) (the agent page keeps its routes and its one script, and gains a sixth capped POST route, Close agent). First numbered 0040 on a branch cut before the sprint-3 decisions took 0040 to 0051.

## Context

One design system now covers Drizzle and Pour, Allowance and Shop3. It ships as a compiled `tokens.css` (the same token names with a value set per product, picked by `<html data-theme>`), two variable fonts (Inter and JetBrains Mono, both under the SIL Open Font License 1.1), and screen files whose styles are written inline, with mock data. The pages here send a Content-Security-Policy of `default-src 'none'` with `style-src 'self'` and `script-src 'self'` (ADR 0020): inline `style` attributes and inline scripts do not run, and fonts were not allowed at all. The screens also show figures the API did not return: what is left of the daily limit, per-agent balances on the list, the card's last four digits, today's spend by rail and today's declined count.

## Decision

- **Replace the stylesheet.** `tokens.css` and `fonts/` are copied unchanged from the handoff into `internal/web/static`, `<html data-theme="allowance">` is set in the layout, and `style.css` is rewritten as one small set of classes on the tokens (rail, panel with a header band and icon chip, rows, wells, list table, buttons, inputs). The policy gains only `font-src 'self'`; no `style=` attribute appears in a template, so a bar's width is an SVG `width` attribute, not an inline style.
- **Interactions stay server-rendered.** Every action is a plain form post or an htmx-boosted link answered by a full templ page, as before. The two pieces of behaviour that need the browser are static files under `script-src 'self'`: `copy.js` (Copy, with a selection fallback) and the live log's `activity.js` (ADR 0051). The shown-once key's "I saved the agent key" box is a `required` checkbox in the form that continues, so it gates Continue without script; Close agent asks again through a `<details>` confirm. Motion is CSS only and off under `prefers-reduced-motion`.
- **The rules that are easy to get wrong** are encoded once: status is plain text and only exceptions carry colour (Frozen and money in flight in `warning`, Declined in `negative`, Closed in quiet grey); money out and holds are `negative` with a true minus (U+2212), and a declined purchase moved nothing, so it has no minus; the agent page shows one headline (left to spend today) with the one line it comes from; figures use tabular numerals; no blur (glass is Drizzle only).
- **Close agent on the agent page.** The screen's Close agent is `POST /agents/{id}/close`, which sends `DELETE /v1/agents/{id}` with the form's own `Idempotency-Key`. Like the other five POST routes of ADR 0051 it is capped at 64 KiB, refuses a cross-site origin and another owner's agent, and is tested submitted twice and twenty times at once. It asks again through a `<details>` confirm, and a closed agent's page offers no forms.
- **One read-side field.** `GET /v1/agents/{id}/balances` gains `spent_today`, read from the same daily counter `get_budget` shows, so "left to spend today" is never summed from a capped purchase list. The other missing figures are left out of the pages, never faked, and tracked as issues #68, #69 and #70.

## Considered Options

- **Replace the stylesheet with one built on the tokens (chosen)** against **extending the old stylesheet.** Extending would keep the old light colours, sizes and element selectors underneath, so every rule would fight the theme and the three repositories would drift apart; the handoff asks for the token names to be the only source of colour, type and spacing.
- **Copy the screens' inline styles and allow `style-src 'unsafe-inline'`** against **classes in a stylesheet (chosen).** Inline styles would weaken the policy on the page that shows an agent key once.
- **htmx and plain forms, answered by the server (chosen)** against **a client-side framework.** A framework would add a build step and a dependency, move rendering out of templ, and need a looser policy; the Allowance screens' interactions are forms, a copy button and a confirm box.
- **Bundled fonts (chosen)** against **a font CDN.** A CDN breaks the rule that no page loads anything from another origin.

## Consequences

- The fonts are data files, not code dependencies. The OFL 1.1 allows bundling and redistribution with the program as long as the copyright and licence travel with them, so `fonts/OFL-Inter.txt` and `fonts/OFL-JetBrainsMono.txt` sit beside the font files and are served with them. They are not yet listed in `docs/deps.md` (a follow-up for whoever may edit it).
- A token change is made in the handoff's `tokens.json` and the compiled `tokens.css` is copied again, unchanged, into each repository.
- The Agents list shows no balances or overview band, the card is named without its last four digits, and the Today band's bar has no card and USDC split, until #68, #69 and #70 land. The agent page's card well has no Add or Return buttons yet.
- A REST client sees one new field on the balances route.
