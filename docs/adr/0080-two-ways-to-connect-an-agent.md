---
status: accepted
---

# An agent connects in two ways, and the gateway never handles a subscription login

Decided by Denton (the two ways) and by Claude under Denton's "pick for me" (the packaging), confirmed 2026-12-11.

## Context

People want to drive Allowance from the AI client they already pay for, or from an API key. Checked on 2026-12-11: Anthropic's terms do not allow a third-party tool to take, store or route a Claude subscription login. The allowed path is that the user signs in to their own client and adds the tool to it as an MCP server.

## Considered Options

- **Your own agent over MCP, or the built-in runner with an API key (chosen).**
- **The gateway logs in with the user's subscription.** Rejected: the provider's terms forbid it.
- **A packaged client plugin.** Rejected for now: the gateway URL and agent key differ per install, so a plugin saves little over one command, and publishing one is an outward-facing step.

## Decision

- **Your own agent:** any MCP client connects to `/mcp` with an agent key (ADR 0019). The user's subscription stays inside their own client.
- **The built-in runner:** runs a model with an API key the operator supplies (ADR 0089).
- Setup prints the one command that adds the gateway to an MCP client, with the URL and the agent key filled in. `docs/clients.md` covers other clients.

## Consequences

- The gateway holds no subscription credentials of any kind.
- A plugin can later wrap the same command without changing the gateway.
