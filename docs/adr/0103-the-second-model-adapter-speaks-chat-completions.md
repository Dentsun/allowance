---
status: accepted
---

# The second model adapter speaks Chat Completions, and the operator sets the provider, the address and the price

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Adds to ADR 0089.

## Context

ADR 0089 decided a second model adapter, "OpenAI-compatible with a base URL the operator sets", prices from configuration, and a runner that may start on any self-hosted gateway. It left open which of OpenAI's two request formats to speak and what the settings are called. Today the runner refuses to start unless its environment is `local`, and it knows one model's price.

## Considered Options

- **Chat Completions (chosen).** The format that OpenAI, OpenRouter, Gemini's compatible endpoint and local model servers accept.
- **The Responses API.** Rejected: newer, but only OpenAI serves it.
- **Both.** Rejected: two adapters for one promise.

## Decision

**Settings** (read by the runner; all optional)
- `ALLOWANCE_MODEL_PROVIDER`: `anthropic` (the default) or `openai`.
- `ALLOWANCE_MODEL_BASE_URL`: required for `openai`. `https`, or `http` only for an address on the operator's own machine. The Anthropic address stays fixed in code, so no setting can send that key elsewhere.
- `ALLOWANCE_MODEL_INPUT_PRICE` and `ALLOWANCE_MODEL_OUTPUT_PRICE`: US dollars per million tokens, as decimal strings. Both or neither.
- `ALLOWANCE_MODEL_API_KEY` is optional when the base URL is on the operator's own machine.

**Price**
- A price from the settings replaces the built-in table. With no price set and a model the table does not know, the runner refuses to start, unless the base URL is on the operator's own machine, where the cost is zero.
- A provider that reports no token counts for a turn ends the run when the price is not zero, because the cost cap could not be kept.

**Where the runner may start**
- The check that the environment is `local` is removed. The refusals in hosted mode and when `CI` is set stay, and the hosted refusal still comes before any key is read.

**The adapter**
- Written with the standard library's HTTP client; no new dependency. Tools are sent as function tools. The finish reasons map onto the runner's own four (end, tool use, cut off, refused). Provider error text never reaches a log or a tool result; errors are fixed sentences, as for the first adapter.

## Consequences

- The cost cap is only as right as the prices the operator sets (ADR 0089).
- Features outside the shared format (prompt caching controls, provider-specific reasoning settings) are not used by the second adapter.
- The gateway's refusal to start in hosted mode with a model key covers the same key setting, so no new hosted check is needed.
