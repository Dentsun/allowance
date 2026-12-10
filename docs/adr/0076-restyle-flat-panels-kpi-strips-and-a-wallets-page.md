---
status: accepted
---

# Restyle: flat panels, KPI strips and a Wallets page

Picked by Claude on Denton's delegation, 2026-12-09. Amends [ADR 0052](0052-design-system-and-new-front-end.md) on the points below and keeps its other rules.

## Context

ADR 0052 gave the pages the handoff's design: translucent white layers over near-black, a header band with an icon chip on every panel, wells inside panels, and three button heights. A refined design for all three products drops most of that: one solid surface with one 1 px edge, no nested wells, veils or header bands, no icon chip beside a panel title, quieter tables, one control height and one radius, and a single connected strip of headline figures. Its Allowance screens also draw a Wallets page, which Allowance did not have. Its muted text colour, `#9aa1b4`, is only 7.7:1 on its own background, below the about 9:1 the design asks of muted text.

## Considered Options

- **Restyle the pages by hand on new Allowance tokens (chosen).** Edit the Allowance block of `tokens.css` and rewrite `style.css` on it, change only the markup the new layout needs, and keep every control, label and selector the tests and the Playwright specs use.
- **Re-copy the handoff's `tokens.json` with a generator.** Rejected: the new design is not in `tokens.json`, and the generated muted colour would miss the contrast target.
- **Build the prototype's extras too** (a collapsing sidebar, agent filters and search, dialogs for create, fund and rules, toasts, per-row spend bars, Fund and Withdraw buttons). Rejected: each needs script or new routes, and none was asked for.

## Decision

- **Tokens.** The Allowance block is `--bg #08090c`, `--surface #0e1015`, `--surface-raised #14171e`, `--line #1d212b`, a new `--edge #2f3544`, `--ink` and `--accent #f2f3f6`, `--accent-ink #08090c`, `--highlight` and `--focus #7aa2ff`, and the unchanged positive, negative and warning colours. `--ink-muted` is `#a8afc0`, not the prototype's value: 9.06:1 on the background, 8.66:1 on a panel and 8.16:1 on a raised surface. `--accent-soft`, `--veil`, `--veil-band`, `--veil-edge`, `--well`, `--glass`, `--glass-edge` and `--shadow-card` are gone. The block is edited by hand and no longer matches `tokens.json`; the shared palette and the Drizzle and Shop blocks are unchanged. A design test computes the contrast ratios from the block.
- **Panels.** One solid `--surface` with a 1 px `--line` edge and a 12 px radius, no shadow. The head is the title over a hairline, with no fill and no icon chip. The key box is `--surface-raised` with an `--edge` border. Wells are transparent or `--bg` with a `--line` border. No layer is translucent, and nothing blurs.
- **Controls.** Every button, text field and select is `--control-height` (40 px) high with the 8 px radius, so form rows still align. The small and tall button sizes are gone. The one bright object on a screen is the white filled primary; other buttons are ghosts with an `--edge` outline, and the danger button is a ghost with red text. Input borders stay `--ink-muted`, because `--edge` is only 1.5:1 on a panel, too faint for a field's edge. Blue is for links, the bar and the focus ring.
- **Tables.** Muted 12 px column headers with no fill, 12 px row padding, right-aligned figures and a solid `--surface-raised` hover.
- **Two KPI strips.** On the Agents page, four connected cells: Spent today, Card balance, USDC balance and Declined. Spent today is the daily-limit sum, card plus USDC, as each row's "spent today" and the agent page's daily-limit line add them; its bar and legend keep each rail apart, and it is the only cell with the split. Task spend (ADR 0073) still never adds currencies together. On the agent page, three cells: Left to spend today (the one headline figure, with the reset time and the per-purchase cap), Spent today (the daily-limit line, the bar and the legend) and Declined. A figure that could not be read is never shown as zero: the Agents strip names the agents that did not answer, and the agent page shows a plain panel that says Today could not be read.
- **The Today "i".** "Left to spend today" has an "i" that opens a native popover explaining the daily limit, the reset at midnight UTC, both rails, the per-purchase cap and that a decline uses none of it. No script.
- **A Wallets page.** `GET /wallets`, behind the session, reads the same batched agent list as the Agents page and shows each agent's name, its card cell with the last four digits, its USDC available and its full wallet address, with the total the read wallets hold. It shows nothing the other pages do not, has no form, no POST route and no Fund or Withdraw button, and leaves out the owner's main wallet and delivery address. The Connections page keeps its USDC wallets panel.
- **Kept from ADR 0052.** Plain-text status, money out in red with a true minus, one headline figure on the agent page, tabular numerals, the bundled self-hosted fonts and no blur.

## Consequences

- Every page has one panel style and one control height, and muted text meets the about 9:1 target on every surface. Design tests check the tokens, the flat panels, the control height, the self-hosted fonts and that no page draws an icon chip.
- A later re-copy of `tokens.json` would undo the Allowance block. Whoever regenerates the file must keep this block or bring `tokens.json` up to date first.
- The Wallets page is one more read of the agent list per visit, the same bounded read the Agents page makes.
- The Agents page no longer shows card and USDC spend as two headline figures; the split is in the Spent today legend.
