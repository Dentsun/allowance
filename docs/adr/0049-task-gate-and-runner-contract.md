---
status: accepted
---

# The task gate and the runner contract

Picked by the brief writer within [ADR 0040](0040-tasks-without-mcp-sessions.md), 2026-12-06. Builds on [ADR 0019](0019-mcp-server.md), [ADR 0021](0021-rest-api-skeleton-and-runtime-pin.md), [ADR 0024](0024-idempotency-keys.md) and [ADR 0041](0041-activity-log-insert-only-and-polled-live.md).

## Context

ADR 0040 says what a task is and when tool calls are refused. It leaves open how the gateway does it:

- Where the one wrapper sits, so no tool call can skip it.
- How a step is counted when calls arrive at the same time.
- Which task decides a call, and what happens to a `failed` task.
- What `start_task` and `finish_task` do in each state.
- How runners talk to the gateway.

The runner routes take an agent key, not an owner token. Idempotency rows are keyed by the owner.

## Considered Options

- **The wrapper.**
  - A wrapper around each typed tool handler (rejected): the SDK checks arguments inside that handler, so a call it refuses for an extra property or an unknown tool name would never be counted or logged.
  - **SDK receiving middleware on `tools/call` (chosen):** it sees every call, and a tool added later cannot bypass it.
- **The step counter.**
  - Read the task, compare, then write (rejected): concurrent calls at the limit all read the old count and all pass.
  - **One conditional `UPDATE ... WHERE steps < max_steps` (chosen):** under READ COMMITTED, a call that waited on the row lock checks the condition again against the committed row, so the limit cannot be passed.
- **The runner's Idempotency-Key.**
  - Keep the owner's key as it is (rejected): two agents of one owner sending the same key and body to `claim` would get each other's stored reply.
  - **Namespace it by the agent in the runner's auth middleware (chosen):** `idempotency.go` stays unchanged.

## Decision

**The gate.**
- One SDK receiving middleware gates every `tools/call` and passes every other method through.
- `start_task` is the only tool exempt from step counting.
- The gate reads the agent's newest task, ordered by uuidv7 ID. With one open task per agent, the open task is always the newest. Then:
  - **The newest task is open.** The call takes a step. One statement, with `now` from the injected clock: `steps + 1`, `running`, `started_at` set on the first call, `WHERE` open `AND steps < max_steps AND cost_micro < max_cost_micro AND` time not spent.
  - **The step returns no row.** The task ends `limit_reached` by a conditional update, and the call is refused. Only the call whose update ended the task writes the `limit_reached` row. If someone else ended the task first, the refusal names its real status.
  - **No task, or the newest ended `done`.** The call runs with no task.
  - **The newest ended `stopped`, `limit_reached` or `failed`.** Every tool but `start_task` is refused with a fixed sentence. `failed` is treated like `stopped`, because ADR 0040 lets the model open its own task only after `done`.
- Calls the SDK refuses are steps and are logged too: an extra property, an unknown tool name.
- Refused calls are logged against the task that refused them.

**`start_task{goal}`.**
- An open task is returned, claimed first if it is queued, so a repeat call is harmless.
- With no open task, it inserts a `running` task (`brain = outside`, the configured limits) only after no task or a `done` one. Otherwise it is refused.
- If a concurrent insert wins, the call reads again and returns the winner.
- `goal` is 1 to 4000 characters.

**`finish_task{summary}`.**
- The open task ends `done` with `summary`, which is at most 4000 characters.
- It is gated and counted like any other tool.

**`brain`.** A label, one of `llm`, `script` or `outside`, checked in the schema. Claim does not filter on it.

**Activity kinds.**
- `tool_call`: one row per call.
- `task`: one row per change. Changes are created, claimed, started, stopped, done, `limit_reached` and each cost report.
- Every row is written through `tasks.Service.Record`, which redacts.
- ADR 0091 adds a third kind, `purchase`: one row per purchase event.

**The runner contract.** These routes sit outside `/v1`, as `/mcp` does, and are not in `openapi.yaml`.
- `POST /runner/tasks/claim` with `{}`. It answers 200 with the owner API's `Task` JSON, or 404 when nothing is queued. A task already running is not queued, so two runners cannot drive one task.
- `POST /runner/tasks/{task}/steps` with `{"cost_micro", "note"}`. It adds cost, never a step.
  - It answers 200 with the `Task`. `status: limit_reached` is the runner's stop signal, so the report that reaches the cap is still a 200.
  - A report on a task that is not running is 409 `task_not_open`.
  - Another agent's task is 404.
- Both routes take the agent key as the bearer token. Every bad key gets the same 401.
- The Idempotency-Key:
  - The owner is the agent's owner.
  - Every key that passes idempotency's own check is rewritten to `<agent ID>:<key>` before idempotency runs.
  - A key of 219 to 255 characters becomes longer than 255 and gets the usual 400. A missing or invalid key is passed through unchanged and gets the same 400.

**New error reasons.**
- `task_open` (409): create while a task is open, including the unique-index race.
- `task_not_open` (409): stop on an ended task, or a cost report on a task that is not running.

## Consequences

- No tool, present or future, runs without passing the gate. The SDK's own argument errors are counted against the task's steps.
- Twenty calls at the step limit pass it exactly up to the limit. The tests prove it.
- The task brief said to rewrite only keys of 218 characters or fewer and to let longer ones through. That would have stored a 219 to 255 character key without the agent prefix, which is the collision the rewrite exists to stop, so every valid key is rewritten instead.
- A runner that reports no cost is bounded by steps and time only, as an outside client is.
