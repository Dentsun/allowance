---
status: accepted
---

# The task row shows Spent and Model cost, each with an "i"

Picked by Claude on Denton's delegation, 2026-12-09. Builds on [ADR 0040](0040-tasks-without-mcp-sessions.md), [ADR 0049](0049-task-gate-and-runner-contract.md) and [ADR 0051](0051-agent-page-balances-route-cookie-stream-and-form-cap.md).

## Context

A task row showed one figure, `cost of max_cost USD`: what the AI model cost the runner. An owner reading it took it for what the agent bought. The two differ, and a task driven from the owner's own Claude reports no model cost at all. The money the agent paid is already on every purchase (`purchases.task_id`), but no task read exposed it. A card purchase is USD and a wallet purchase is USDC, and the two must never be added together.

## Considered Options

- **A grouped query and a `spent` list on the task (chosen).** One query sums the approved purchases of the tasks being answered, grouped by task and currency. The task reply carries `spent`, a list of `{amount, currency}`, so the page and the API agree.
- **A `spent` column on `tasks`, kept up to date at settlement.** Rejected: a second copy of a figure the purchases already hold, written from every settlement path (including the reconciler and refunds), so one missed path leaves it wrong.
- **One query per task row.** Rejected: an N+1 on every page render and every list call.
- **A single sum, with the currencies converted or ignored.** Rejected: there is no rate, and USD and USDC are different money.

## Decision

- `SumTaskSpend` (`db/queries/tasks.sql`) selects `status = 'approved'` purchases of one agent whose `task_id` is in a list, grouped by `task_id, currency`. A declined, refunded, expired, reserved, paying or paid-no-delivery purchase does not count. Refunded is out on purpose: the money came back. No migration: `agent_id` plus the task list is covered by the `(agent_id, dedupe_key)` index and the table is small per agent.
- `Task` gains a required `spent`: `[{"amount": "18.00", "currency": "USD"}, {"amount": "1.00", "currency": "USDC"}]`, one entry per currency, in currency order, `[]` when the task bought nothing. Every reply that carries a task has it: create, list, get, stop, and the runner's claim and step replies. The list makes one query for all its tasks.
- The agent page's task table splits the old "Used" column into Steps, Spent and Model cost. Spent reads "18.00 USD, 1.00 USDC" or "nothing". Model cost reads `{cost} of {max_cost} USD`, as before.
- Each of the two headers has an `i`: a `<button popovertarget>` that opens a `popover` element, with `aria-describedby`, keyboard reachable, no script and no inline style, so the page's CSP is unchanged. Model cost's text says it is what the AI model cost to run the task, as reported by the runner, against the task's cap, and that a task driven from the owner's own Claude reports none. Spent's says it is what the agent paid in approved purchases during the task.

## Consequences

- The Model cost figure keeps meaning the model's cost, and the money the agent spent has its own figure, per currency.
- Stored replies of the stop route (sealed, 24 hours, [ADR 0026](0026-stored-replies-are-kept-24-hours.md)) hold the `spent` of the moment of the first call; a repeat inside the window replays it. A read after the window is always current.
- `spent` counts a purchase when it is approved, so a card purchase approved after the owner stopped the task still counts toward the task it was started under; a later read shows it.
- The runner's step reply now costs one extra query per step.
