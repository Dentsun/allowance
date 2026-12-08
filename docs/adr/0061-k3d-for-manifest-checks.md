---
status: accepted
---

# k3d for manifest checks

Picked by Claude on Denton's sprint-5 delegation, 2026-12-07, the same rule as Drizzle and Pour's sprint-5 one. Builds on [ADR 0059](0059-hosted-deploy-shape.md).

## Context

The hosted base must be applied to a real cluster before the VM sees it. The agents' guard hook denies `kubectl` and `helm`, so that no agent touches a cluster it did not create. A local cluster is needed that cannot be confused with a real one.

## Decision

- **k3d is the local cluster** for manifest checks. It runs k3s in Docker, which is the same distribution as the VM.
- **The cluster is `allowance`, with context `k3d-allowance`.** It sits next to Drizzle's `k3d-drizzle` and never touches it. Every `kubectl` call in the Makefile names its context.
- **`kubectl` runs only against a `k3d-*` context.** `make hosted-secrets` refuses any other context before it writes or applies anything. On the VM, the install creates the Secret from the copied file, because the VM's context is not a k3d one.
- **The guard hook is unchanged.** An implementer writes the k3d targets and lists the commands, and the lead runs them in the check step: `make k3d-check`, then `make k3d-down`.
- **`make k3d-check`** builds the image, creates the cluster if needed and imports the image. It then runs `hosted-secrets`, applies the base, waits for both rollouts and reaches `/readyz` through a port-forward on 18081. On a failure it prints the gateway's last 50 log lines.

## Considered Options

- **k3d (chosen)** against **kind (rejected)** and **Docker Desktop's cluster (rejected).** kind runs upstream Kubernetes, not k3s. Docker Desktop's cluster has a context that is not marked as local, so a context rule could not tell it from a real one.
- **An exception for k3d in the guard hook (rejected).** The hook is configuration, which agents never edit.

## Consequences

- k3d and kubectl must be on the lead's PATH. `make k3d-check` refuses plainly when either is missing.
- Neither tool runs in `make test`. The manifest and `hosted-secrets` tests there parse the YAML and use a fake `kubectl`.
