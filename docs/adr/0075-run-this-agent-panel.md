---
status: accepted
---

# The "Run this agent" panel: the owner's own Claude as the runner

Picked by Claude on Denton's delegation, 2026-12-09. Builds on [ADR 0019](0019-mcp-server.md), [ADR 0040](0040-tasks-without-mcp-sessions.md) and [ADR 0053](0053-hosted-mode.md), whose hosted-only "Connect an MCP client" section this replaces.

## Context

An owner can queue a task for an agent, and the LLM runner claims it with a model key the gateway holds. Most owners have no such key and have a Claude they already pay for. Claude Code can connect to the gateway's `/mcp` with the agent's key, call `start_task` to claim a queued task, and do it with the shop tools and `pay_checkout`. The only missing piece was telling the owner how. The page told only a hosted visitor, with a bare header line and no commands.

## Considered Options

- **A panel on every agent's page with the commands to paste into Claude Code (chosen).** The gateway holds no model key and runs no model: the owner's Claude is the runner, under the same rules, the same task limits and the same activity log as any outside client.
- **MCP OAuth, so claude.ai connectors and Claude Desktop connect without a header.** Deferred. It needs an authorization server on the gateway: a second credential type next to the agent key and more attack surface. The panel and the README say a claude.ai connector needs it and that it is not offered yet.
- **A hosted runner: the gateway runs a model for the owner.** Deferred. The gateway would hold a model key and spend it for owners, which ADR 0053 forbids on a hosted gateway and which needs billing.
- **Show the real key in the panel.** Rejected (P4): the key is shown once, at creation or rotation, and no page can read it again.

## Decision

- Every non-closed agent's page has a "Run this agent" panel (the old hosted-only section, same `#mcp-client`). It shows a copyable `claude mcp add --transport http allowance <url>/mcp --header "Authorization: Bearer <your agent key>"`, the bare MCP URL for other clients, a note that the key was shown once and that Rotate key makes a new one and stops the old, and a pointer to `docs/clients.md`.
- When the agent has a queued task, the panel also shows the prompt to paste: "Call start_task, do the task it returns using the shop tools and pay_checkout, then call finish_task with a summary." It shows no prompt otherwise, and none when the task list could not be read.
- The key is a placeholder in the command. The page never has the key, and a test asserts the panel never holds it, after a rotate as well.
- The URL is `ALLOWANCE_PUBLIC_URL` when set, else `http://127.0.0.1:<ALLOWANCE_HTTP_PORT>`. A new optional `ALLOWANCE_SHOP_URL`, checked as the public URL is (https, or http only when `ALLOWANCE_ENV` is `local`; no credentials, query or fragment), adds a second line, `claude mcp add --transport http shop3 <shop>/mcp`. Unset, there is no shop line. The gateway does not call this URL: a checkout talks to the shop the seller named, never one an owner or the model chose.
- The panel links the client guide only on a hosted gateway, whose visitors have no copy of the repository. The pages link no other origin.

## Consequences

- An owner with Claude Code and no model key can run any agent. The gateway still checks the agent's key and the owner's rules on every call, and a run from the owner's Claude reports no model cost (ADR 0073).
- The default local URL is wrong behind a proxy or a different host name; an operator who has one sets `ALLOWANCE_PUBLIC_URL`.
- Claude Desktop and claude.ai connectors still cannot connect without MCP OAuth. Claude Code and any client that sends a bearer header can.
