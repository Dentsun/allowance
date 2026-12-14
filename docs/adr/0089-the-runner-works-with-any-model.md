---
status: accepted
---

# The built-in runner works with any model

Decided by Denton (any model) and by Claude under Denton's "pick for me" (how), confirmed 2026-12-11. Amends ADR 0042.

## Context

The runner has a `Model` interface with one provider, Anthropic, and a price table that knows one model (ADR 0042). It starts only in a local environment. A task's cost cap needs a price for whatever model runs.

## Considered Options

- **Two adapters: Anthropic, and OpenAI-compatible with a base URL the operator sets (chosen).** The second request format is accepted by OpenAI, OpenRouter, Gemini's compatible endpoint and local model servers.
- **A multi-provider library.** Rejected: a new dependency in the loop that spends money, for providers the second adapter already reaches.
- **Anthropic only.** Rejected by Denton.

## Decision

- The runner has two model adapters behind the existing interface, and no new dependency.
- The operator sets the model's input and output price in configuration. With no price set, the runner refuses to start, unless the base URL is on the operator's own machine, where the cost is zero.
- The runner may start on any self-hosted gateway. It stays off in hosted mode (ADR 0053) and in CI.
- The gateway never handles a subscription login (ADR 0080).

## Consequences

- Provider-specific features outside the shared format are not used by the second adapter.
- The cost cap is only as right as the prices the operator sets.
