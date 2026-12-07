---
status: accepted
---

# Tasks without MCP sessions: one open task per agent, opened by the owner or by start_task

Decided by Denton, 2026-12-06. Builds on [ADR 0019](0019-mcp-server.md), which stays as it is, and amends the A2.1 task text.

## Context

A task groups an agent's tool calls under one goal and one set of limits. The A2.1 task text had the gateway open one task per outside MCP session, so an outside client's calls would still group in the activity log. But `/mcp` is stateless Streamable HTTP with one agent key per request (ADR 0019): there is no session to hang a task on. Two more questions follow from dropping sessions:

- What happens to a tool call when the agent has no open task. The scenario files and outside clients that never start a task must keep working.
- How the owner's stop and a limit stay final, when the model itself can ask for a new task.

## Decision

- **One open task per agent.** A task is open while it is `queued` or `running`; a partial unique index on the agent allows only one.
- **Two ways to open it.** The owner queues one (`POST /v1/agents/{id}/tasks`) and a runner claims it, or the agent calls the new tool `start_task{goal}`, which claims a queued owner task if there is one. `finish_task{summary}` ends the task `done`.
- **The task is found by the agent's key, not by a session.** Every tool call made with that key is logged against the agent's open task.
- **A call with no open task still runs** and is logged with `task_id` null, so scenario files and outside clients that never start a task keep working.
- **Stop and limits are final for the model.** After a task ends `stopped` or `limit_reached`, every tool except `start_task` fails with a plain error, and `start_task` may then only claim a task the owner has queued, never open one. The agent may open its own task only when it has none before, or its last one ended `done`.
- **A step is one tool call**, counted by the gateway itself: it cannot see an outside client's model turns. Cost comes only from the runner's `steps` reports.
- **Defaults:** 30 steps, 300 seconds and $0.50 per task (`ALLOWANCE_TASK_MAX_STEPS`, `ALLOWANCE_TASK_MAX_SECONDS`, `ALLOWANCE_TASK_MAX_COST`).

## Considered Options

- **One open task per agent, found by the agent's key (chosen).** `/mcp` stays stateless, and the same rule serves the scripted runner, the LLM runner and outside clients.
- **One task per MCP session (the old task text, rejected).** It needs session state on `/mcp`, which ADR 0019 rules out, and a client that reconnects would split one piece of work across tasks.
- **Refuse every tool call without an open task (rejected).** It breaks the scenario files and outside clients that never start a task.

## Consequences

- The activity log groups an outside client's calls only if it calls `start_task` or claims an owner's task; otherwise its rows carry no task.
- Neither the owner's stop nor a limit can be undone by the model: only the owner can queue the next task after one.
- Step limits count tool calls, not model turns, so a model that thinks for many turns between calls uses few steps; the time and cost limits cover that case.
- An outside client reports no cost, so its tasks are bounded by steps and time only.
