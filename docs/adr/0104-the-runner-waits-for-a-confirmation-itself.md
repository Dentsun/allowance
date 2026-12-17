---
status: accepted
---

# The built-in runner waits for a confirmation itself, through a read that costs no step

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Adds to ADRs 0082 and 0049. Amends ADR 0042.

## Context

A pay tool can answer `awaiting_confirmation` (ADR 0082). The agent is told to call again later with the same request. The built-in runner passes that answer to the model and does nothing else. Every repeat call then costs one of the task's steps and one paid model turn, and a task ends after 300 seconds and 30 steps by default while a confirmation may take 15 minutes.

Waiting matters: with `pay_x402` the result of the purchase is the content the agent bought. An agent that gives up never receives it, even though the owner's later confirm still pays (ADR 0090).

## Considered Options

- **The runner waits, with no model turn, by a read that costs no step (chosen).**
- **Pause the task's clock while a purchase waits.** Rejected for now: it changes the task gate, which is a safety limit, and an agent could stretch its own time by parking purchases. It can be added on top of this decision.
- **Tell the model to call again, in the prompt only.** Rejected: each poll costs a step and a model turn.
- **End the task as soon as a purchase waits.** Rejected: the agent never gets what it bought.

## Decision

- A new runner route, `GET /runner/purchases/{id}`, authenticated by the agent key like the other runner routes, returns the status and the confirmation deadline of one of the agent's own purchases. Another agent's purchase is not found. It is a read: it takes no step and reports no cost.
- When a pay tool of the gateway answers `awaiting_confirmation`, the runner does not go back to the model. It reads the purchase every five seconds until the status changes, the confirmation deadline passes, or 30 seconds before the task's time limit, whichever comes first.
- It then repeats the same tool call once, which costs one step, and gives that result to the model. If the purchase is still waiting, the result says the owner has not answered, and the system prompt tells the model to finish the task and say so.
- With less than 30 seconds of task time left, the runner does not wait.
- The task's limits are unchanged, and so are the tool descriptions an outside agent reads.
- The reference document says that an operator who uses confirmations with the built-in runner should set the task time above the confirmation wait.

## Consequences

- Waiting costs no model money and one step.
- A confirmation that takes longer than the task's remaining time ends the task with a summary that says the purchase is waiting. The purchase is still paid if the owner confirms later; the agent does not receive the content in that task.
- A new acceptance scenario, **B29**, runs a task on an agent that confirms every purchase, has the owner confirm during the run, and checks the model receives the paid result with no extra model turn.
