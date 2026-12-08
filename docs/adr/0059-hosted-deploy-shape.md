---
status: accepted
---

# Hosted deploy shape

Picked by Claude on Denton's sprint-5 delegation, 2026-12-07. Builds on [ADR 0053](0053-hosted-mode.md), [ADR 0055](0055-testnet-faucet-pool.md) and [ADR 0056](0056-rate-limits.md).

## Context

The hosted demo runs on one k3s node next to Drizzle and Shop3, and Drizzle's deploy script installs all three. Each repo owns its manifests. Allowance has to say what it needs from the cluster: a database, its secrets, a public host and a start order. The VM is arm64 and has no registry: the images are built on the VM and imported into the node.

## Decision

- **One Kustomize base,** `deploy/k8s/allowance/`, in plain YAML, with namespace `allowance`. It holds `namespace.yaml`, `configmap.yaml`, `postgres.yaml`, `gateway.yaml` and `ingress.yaml`.
- **Allowance keeps its own Postgres,** as a StatefulSet. It uses `postgres:18.7-trixie`, the Compose tag (multi-arch), user `allowance` and database `allowance_demo`. Its data is a 1 GiB volume claim mounted at `/var/lib/postgresql`, the parent of the versioned directory Postgres 18 uses. It is reached through a headless Service `postgres`.
- **The gateway** is Deployment `gateway`, with Service `gateway` on 8081. Readiness is `/readyz` and liveness is `/healthz`. It takes `envFrom` the ConfigMap `allowance-config` and the Secret `allowance-secrets`.
- **One replica, `strategy: Recreate`.** The relayer's nonce and the rate limiters (ADRs 0056 and 0063) live in one process. The default RollingUpdate starts a second pod during a rollout, which would mean two relayers sending with one nonce and two sets of limiters.
- **No Secret object in the base.** `make hosted-secrets` creates `allowance-secrets` before the base is applied. If the base held the same Secret, `apply -k` would blank its values (empty `stringData`) or delete them (no `data`, through apply's merge on the last-applied state).
  - The key list lives in `secrets.example.env`, names and comments only. It is not a kustomize resource.
  - The keys are `ALLOWANCE_JWT_KEY`, `ALLOWANCE_MASTER_KEY`, `ALLOWANCE_DATABASE_URL` and `ALLOWANCE_PG_PASSWORD`. The Postgres password must equal the one inside the URL.
  - `ALLOWANCE_FAUCET_KEY` and `ALLOWANCE_RELAYER_KEY` are written only when set.
- **Placeholder hosts.** Kustomize has no environment substitution, so the base carries `allowance.localhost` in two places: the Ingress rule host and `ALLOWANCE_PUBLIC_URL`. It also carries `https://accounts.drizzle.localhost` as `ALLOWANCE_ISSUER_DRIZZLE_URL`. Drizzle's deploy script replaces all three. `*.localhost` keeps the base usable on k3d as it is, and neither URL is called at start.
- **The Ingress** is a plain `networking.k8s.io/v1` Ingress with `ingressClassName: traefik` and no TLS block. TLS and the certificate resolver belong to Drizzle's Traefik setup.
- **One image, `allowance-gateway`,** holds every Allowance binary the cluster runs. Today that is only the gateway, and a Job that needs another binary adds its build line and sets `command`. The Dockerfile cross-compiles (`FROM --platform=$BUILDPLATFORM`), so only the final stage is per-platform. `make images` builds the native platform, and `make images-arm64-check` builds arm64 under emulation and checks that its binary starts.
- **Start order.** Kustomize sorts a Deployment before a StatefulSet, so the order is not left to apply. An init container on the gateway waits for `pg_isready -h postgres`. Without it, the gateway exits on its migration and crash-loops until Postgres is ready.
- **Every container has memory requests and limits:** Postgres 256Mi and 512Mi, the gateway 128Mi and 256Mi (the Compose values), and the wait 16Mi and 32Mi.

## Considered Options

- **One Postgres shared by the three apps (rejected).** Schemas and roles stay apart only by care, and a demo reset could touch another app's data.
- **Helm (rejected).** It is a new tool, and the agent guard denies it.
- **A Secret manifest with empty values in the base (rejected).** It clobbers the real values, as described above.
- **Kustomize `replacements` for the host (rejected).** They run in the base, so an overlay could not change the value afterwards.

## Consequences

- Drizzle's deploy script must run the Secret step before `apply -k`, and replace the three placeholder fields.
- Allowance's memory on the node is 768Mi of limits and 384Mi of requests at steady state.
- No pod security context is set yet. The image runs as uid 10001, but `runAsNonRoot` needs `runAsUser` too, and that is left for a later task.
