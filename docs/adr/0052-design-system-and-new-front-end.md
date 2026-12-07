---
status: accepted
---

# The pages use the shared design tokens and bundled fonts, with no inline style or script (amends 0020)

Chosen by the porting agent on 2026-12-06, under the authority Denton gave when he asked for the Drizzle, Allowance and Shop3 design handoff to be applied to the three repositories. It amends ADR 0020: the page policy gains `font-src 'self'` and the page routes gain `/agents/{id}` and its freeze, key and close forms.

## Context

One design system now covers Drizzle and Pour, Allowance and Shop3. It ships as a compiled `tokens.css` (the same token names with a value set per product, picked by `<html data-theme>`), two variable fonts (Inter and JetBrains Mono, both under the SIL Open Font License 1.1), and screen files whose styles are written inline. The pages here send a Content-Security-Policy of `default-src 'none'` with `style-src 'self'` and `script-src 'self'` (ADR 0020), so inline `style` attributes and inline scripts do not run, and fonts were not allowed at all.

## Considered Options

1. Copy the screens' inline styles into the templates and relax the policy to `style-src 'unsafe-inline'`. Fastest to port, but weakens the page that shows an agent key once.
2. Load the fonts from a font CDN. Breaks the rule that no page loads anything from another origin.
3. Bundle `tokens.css` and the fonts in `internal/web/static`, write one small stylesheet of classes on the tokens, add `font-src 'self'`, and do the one piece of behaviour (Copy) in a static `copy.js`.

## Decision

Option 3. `tokens.css` and `fonts/` are copied unchanged from the handoff; `style.css` replaces the old stylesheet; `<html data-theme="allowance">`. The policy gains only `font-src 'self'`. Copy uses the clipboard where the browser allows it and selects the text otherwise. The shown-once key's "I saved the agent key" box is a `required` checkbox in the form that continues to the agent, so it gates Continue without script. Closing an agent asks again through a `<details>` confirm, also without script.

## Consequences

- The fonts are data files, not code dependencies; their licence (OFL 1.1) allows bundling and redistribution with the program as long as the notice travels with them, so `fonts/OFL-Inter.txt` and `fonts/OFL-JetBrainsMono.txt` sit beside the font files. A token change is made in the handoff's `tokens.json` and the compiled file is copied again.
- The screens assume figures the API does not return yet: per-agent USDC and card balances, the card's last four digits, today's spend split by rail, today's declined count, and which agents use a connection. The pages leave those out rather than show placeholders; they return when the API carries them.
