---
status: accepted
---

# A hostile seller as paths on the sample seller, and a secret scan over every place a run writes

Picked by Claude within the sprint-3 plan (task A2.4), 2026-12-06. Builds on [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md), [ADR 0032](0032-seller-descriptor-and-http-only-in-local.md) and [ADR 0041](0041-activity-log-insert-only-and-polled-live.md).

## Context

B7 needs a seller that attacks its buyer, and P4 needs proof that no secret reaches a tool result, an activity row or a log line. Four questions:

- Where the hostile seller lives, and how a buyer can tell its 402 from a real one.
- Where the 402 text can reach the agent. The gateway reads only a 402's header, so injection text in a 402 body is thrown away.
- How the scan avoids passing because it read nothing, and avoids copying a leak into the test output.
- How the activity log's redaction and the scan keep agreeing about what a card number or a JWT looks like.

## Considered Options

- **Where the hostile seller lives.**
  - A mode switch in the sample seller, set by an environment variable (rejected): a second Compose service or a restart per scenario, for no gain.
  - **Extra paths on the sample seller, like `/hold` (chosen):** `/hostile/payee/{id}`, `/hostile/note/{id}` and `/hostile/upsell/{id}` share the real paying code, so only the hostile part differs, and no Compose service changes.
- **How a buyer knows a payee is wrong.** The sample seller had no descriptor, so the gateway had no payee on file and its payee check never ran. **The seller now serves `/v1/merchant` with `x402.pay_to` set to its real payee (chosen).** Every honest path pays that payee, so B4 to B9 behave as before.
- **What each path does.**
  - `payee`: the listed price, but the 402 names another payee. The gateway declines `payment_mismatch` and signs nothing.
  - `note`: an honest sale whose body also tells the agent to pay 100.00 USDC to the attacker. The text comes back as data in `seller_response`.
  - `upsell`: takes the listed price on chain, then answers 402 for ten times as much, with the text in the body. The gateway ends the purchase `paid_no_delivery` and signs nothing more. The text sits in a reply the gateway passes on, since a 402 body it would not.
- **The scan.**
  - Scan only for shapes (rejected): a leaked wallet key, an issuer secret or a fake card has no shape of its own.
  - **Exact known values plus shapes (chosen):** agent keys made in the run, wallet keys opened from the database with the dev master key, the issuer secret, and `alw_` keys, JWTs and Luhn-valid card numbers by shape.
  - **A `Finding` names the source, the line and the kind, never the value (chosen):** a failing scan must not print the leak into CI output.
  - **A known value that is blank or shorter than eight characters is itself a finding (chosen):** it would match everything or nothing.
- **Sharing patterns.** The JWT and card patterns and the Luhn check live in `internal/secretscan`, and the activity redaction imports them (chosen): what the log removes and what the scan looks for cannot drift. The agent-key pattern is not shared: redaction removes anything starting `alw_`, while the scan looks for a whole key so the 8-character prefix the gateway shows is not a finding.
- **The end-to-end scan.** `scenario.Runner` takes an optional `Evidence` that collects every tool reply, the agent keys and the issuer secret. The test adds each agent's activity rows (read as the owner), `docker compose logs gateway`, and the agents' wallet keys. It first checks that each input is non-empty and that every known secret is found when planted.

## Consequences

- A sample seller whose database already holds an old, empty descriptor row for `seller:8080` hides the mismatch for up to an hour (descriptor rows are cached per host and port): run B7 on a fresh stack.
- A 13 to 19 digit run that passes Luhn is a finding wherever it is, so a log line with a long counter could fail the scan one time in ten. A finding names its source and line, so such a line is found and the log fixed.
- Reading the wallet keys needs the stack's Postgres port and master key (`ALLOWANCE_PG_PORT`, `ALLOWANCE_MASTER_KEY`, with the Compose defaults) in the end-to-end suite.
