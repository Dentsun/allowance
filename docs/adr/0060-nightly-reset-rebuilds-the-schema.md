---
status: accepted
---

# The nightly demo reset rebuilds the schema

Picked by Claude on Denton's sprint-5 delegation, 2026-12-07. Builds on [ADR 0041](0041-activity-log-insert-only-and-polled-live.md), [ADR 0045](0045-withdrawals-through-a-relayer.md), [ADR 0055](0055-testnet-faucet-pool.md) and [ADR 0059](0059-hosted-deploy-shape.md).

## Context

The hosted demo collects owners, agents, purchases and activity every day, and it should start fresh each night. Two things are in the way:

- **The activity log cannot be emptied row by row.** Its trigger refuses `UPDATE`, `DELETE` and `TRUNCATE`, for the table's owner too (ADR 0041).
- **The agents' wallets hold testnet USDC from the faucet pool** (ADR 0055). Each wallet's key is sealed in the database. Once the database is cleared, the key is gone and so is the money.

## Decision

- **`cmd/resetdemo` rebuilds the schema.** It runs `drop schema public cascade; create schema public`, then the gateway's own embedded migrations. That drop also removes goose's version table, so every migration runs again, and the activity trigger comes back with its table. The reset never issues `DELETE`, `TRUNCATE` or `ALTER` on `activity`.
- **It refuses before any connection unless confirmed.** `ALLOWANCE_RESET_CONFIRM` must equal the name of the database in `ALLOWANCE_DATABASE_URL`, which is `allowance_demo` for the hosted demo. The URL is parsed once, without connecting. The pool is then opened from that same parsed config, so the database rebuilt is the one confirmed.
- **It refuses while the gateway answers.** It sends a `GET` to `/readyz` at `ALLOWANCE_GATEWAY_URL`. Any reply means up, a 503 included. Only a failed connection or no reply within 5 seconds means down. The URL is required, and the CronJob sets the in-cluster Service, `http://gateway:8081`. The public host goes through Traefik, which answers even when the gateway is down.
- **It sweeps each wallet to the pool first.** For every agent with a positive balance:
  - the agent's wallet signs an EIP-3009 transfer of its whole balance to the pool, with the withdrawal signer, and the withdrawal relayer sends it (ADR 0045);
  - the transfers share one deadline, 5 minutes, the withdrawal window, which is also their `validBefore`;
  - the token is read until each transfer is spent or the deadline has passed, and a transfer still unspent after its `validBefore` can never land.
- **What is still open at the deadline is written off.** Its balance stays in the agent's wallet, and the rebuild loses the key. A relay that fails is read back like the others, since its reply may have been lost. Without a pool key or a relayer nothing can move, so every balance is written off. The loss is bounded by the daily grant cap: at most the day's grant count times the grant.
- **It stops before the rebuild** when a wallet cannot be read or signed for, since rebuilding then would lose money that could be recovered. The next night's run tries again.
- **One result line,** `reset done`, with the agents swept, the total swept, and the count and total written off. It holds no address and no key.
- **A CronJob, `allowance-reset`,** at `0 3 * * *` with `timeZone: Etc/UTC` and `concurrencyPolicy: Forbid`. It skips a run missed by more than 30 seconds, makes one try a night (`backoffLimit: 0`) and is stopped nine minutes after it starts. That keeps it clear of the demo agent at 03:10. It runs `resetdemo` from the `allowance-gateway` image (ADR 0059). It takes its environment from the ConfigMap, which holds `ALLOWANCE_RESET_CONFIRM`, and from the Secret.

## Considered Options

- **Delete the rows (rejected).** The activity trigger refuses it, and weakening the trigger for the reset would weaken it for everything.
- **Archive the activity log, then delete (rejected).** It needs new storage and a second retention story, and the trigger would still have to be lifted.
- **Rebuild the schema (chosen).** No row is deleted, the trigger is never touched, and the schema is exactly the one the migrations make.
- **Sweep through `purchases.Service.Withdraw` (rejected).** Its funds check subtracts open reservations and pending withdrawals. It would decline a full-balance sweep for an agent left with a reserved purchase, and the withdrawal rows it writes are dropped seconds later. The sweep uses the same signer, nonce scheme and relayer directly, and asks the token, as the reconciler does.

## Consequences

- **Pending decision: who stops the gateway.** Nothing in the cluster scales the gateway to zero yet. Left to its schedule, the Job finds the gateway up and exits 1 without touching anything. Until this is decided, the operator runs the order written in `reset-cronjob.yaml`: scale to zero, create a Job from the CronJob, scale back to one. The options are:
  - a ServiceAccount, Role and RoleBinding (scale on `deployments/gateway`) and a kubectl image in init and final steps, which is a new image and so a new ADR;
  - `resetdemo` calls the Kubernetes API itself with the pod's token, which needs the same RBAC and no new image;
  - keep only the refusal and reset by hand.
- The faucet's daily count lives in the rebuilt schema, so it starts fresh each night.
- The tests run only on a testcontainers database and Anvil. The e2e test runs the binary against `make up`'s database with the gateway up and checks that it refuses. No test ever touches the hosted database.
