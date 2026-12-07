---
status: accepted
---

# The LLM runner: a Model interface, Anthropic as the first provider, a fake for tests, a $0.50 cap per task

Decided by Denton, 2026-12-06. Builds on [ADR 0012](0012-go-libraries-and-tools.md), [ADR 0025](0025-yaml-scenario-files-and-the-scripted-runner.md) and [ADR 0040](0040-tasks-without-mcp-sessions.md), and amends the A2.2 done-when.

## Context

The runner has a scripted brain (ADR 0025). A2.2 adds `--brain=llm`, where a language model picks the tool calls. The task's done-when asked for runs with at least two different providers, which needs two providers' API keys: a key is a hard stop, and no key may sit in the repo, in Compose, in CI or in a test. Open questions were the shape of the integration, the library, where the key comes from, and how cost is bounded.

## Decision

- **A `Model` interface:** `Turn(ctx, history, tools) (Reply, Usage, error)`. One real provider and a fake implement it; more providers implement the same interface later.
- **The first provider is Anthropic's Messages API**, default model `claude-sonnet-5-5`, through the official Go SDK `github.com/anthropics/anthropic-sdk-go/v2`. If the SDK's `go` directive needs more than Go 1.25.4 (checked in the task), the provider uses raw HTTP instead.
- **Cost cap $0.50 per task.** Cost is micros computed from the reported token counts by integer arithmetic, from a small per-model price table checked against Anthropic's pricing page when the task is built (Sonnet 5.5 was $2 and $10 per million input and output tokens). An unpriced model is refused.
- **The key comes only from `ALLOWANCE_MODEL_API_KEY`**, and is redacted in `String` and `LogValue`.
- **Off in CI** (`CI` set) **and anywhere `ALLOWANCE_ENV` is not `local`**, so a hosted demo never runs it. The scripted runner stays the default brain.
- **Done-when:** B4's task completes with the fake model in `make test-e2e`; Denton runs the real provider once by hand with his own key.

## Considered Options

- **One provider-neutral library so any model works (rejected).** It adds a layer for providers nobody runs yet; the interface keeps that door open at the cost of one small type.
- **The official SDK (chosen)** against **raw HTTP** (kept as the fallback): the SDK gives typed tool-use blocks, typed errors for a wrong key, and retries on 429 and 5xx.
- **Two real providers in the done-when (rejected):** two keys, both hard stops, for no extra coverage of the gateway.

## Consequences

- A new dependency (the Anthropic Go SDK); the version and its `go` directive check are recorded when A2.2 lands.
- No test ever needs a key: tests use the fake model or an `httptest` server.
- A second provider, a safer home for the key than an environment variable, and an LLM runner on a hosted demo are backlog.
- Prices change; the table is checked by hand when a model is added.
