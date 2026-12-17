---
status: accepted
---

# A seller the agent names cannot be an internal address, outside local mode

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Closes the open note in ADR 0018. Amends ADR 0091.

## Context

The agent supplies the URL for `pay_x402` and the shop for `pay_checkout`. The host must be a DNS name and, outside local mode, the scheme must be `https`. Nothing checks what the name resolves to. A name that resolves to a private or loopback address (for example a cloud metadata service) is fetched, and for an unpaid resource the reply goes back to the agent. An agent that follows text planted by a seller could use this to read services inside the operator's network.

ADR 0018 recorded this as a limit of a testnet project. ADR 0078 has since raised the bar for anything that can touch real keys, and ADR 0091 built a guard for webhooks that refuses such addresses at connect time. ADR 0091 left the seller client alone because sellers in the local stack are on private addresses.

## Considered Options

- **Guard the hosts the agent names; trust the hosts the operator lists (chosen).**
- **Leave it as a documented limit.** Rejected: the open tool can be run with real money.
- **Guard every outbound call.** Rejected: the local stack, the payment provider and an issuer on the operator's own network are private on purpose.

## Decision

- The connect-time guard of ADR 0091 moves to a shared package and is used by two clients: the webhook client, unchanged, and a guarded seller client.
- Outside local mode, a call to a host the agent named goes through the guarded client. It refuses private, loopback, link-local, shared-range and multicast addresses at connect time, with no proxy and no redirects. Checking at connect time also covers a name that resolves differently on a second lookup.
- Hosts the operator lists are trusted and use the unguarded client: the hosts in `ALLOWANCE_SELLER_HTTP_HOSTS`, and the hosts in a new optional list `ALLOWANCE_SELLER_PRIVATE_HOSTS` for an `https` seller on a private address.
- Calls to a URL from the operator's configuration (a payment provider, an issuer, the chain node, a custody provider) are not guarded.
- In local mode nothing changes.
- A refused connection declines the purchase the way an unreachable seller does. The tool result does not name the address; the log does.

## Consequences

- An operator who runs a seller on a private network outside local mode must list its host.
- The guard is one implementation with two users, so a range added for webhooks protects seller calls too.
- An agent can still reach any public host its rules allow. The guard is about the operator's own network, not about which sellers are allowed.
