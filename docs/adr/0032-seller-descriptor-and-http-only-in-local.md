---
status: accepted
---

# The gateway reads a seller's descriptor before the first call, and plain-http sellers work only in a local environment

Picked by Claude on Denton's delegation ("pickforme"), 2026-12-06. Amends [ADR 0018](0018-amounts-and-payees-come-from-the-seller.md): its rejection of a `local` mode flag is reversed, and its rule that the owner's payee on file is the only payee check gains a second source.

## Context

Shop3 publishes a descriptor at `GET /v1/merchant`: its merchant ID, its four-digit merchant category code, the API version of its checkout, and, when NFT sales are on, an `x402` block with the address that gets paid (`pay_to`) and whether a purchase takes a delivery address (`deliver_to`). The gateway so far knew a seller only by its host, so a 402 offer could name any payee, the category rule had nothing to match, and an NFT bought for an owner went to the agent's wallet. The `seller_descriptors` table has been in the schema since the first migration, with no code behind it.

ADR 0018 allowed plain `http` only for hosts in `ALLOWANCE_SELLER_HTTP_HOSTS` and rejected a `local` flag as a second switch to get wrong. With the combined setup (ADR 0031) the list has two entries, and nothing stops someone from setting it on a gateway that faces real sellers.

## Decision

- **`ALLOWANCE_ENV` is `local` or `production`, and the default is `production`.** `config.Load` refuses to start when `ALLOWANCE_SELLER_HTTP_HOSTS` is set and the environment is not `local`. Compose and `env.example` set `local`. Refusing is louder than ignoring the list, which would leave an operator wondering why a seller is rejected.
- **The descriptor is read before the first call to the seller**, after the lookup for an earlier purchase with the same request ID, so a replay never fetches. It is not read when an owner adds the host: that happens inside the idempotency transaction with the agent row locked, where no outside call may run. The fetch goes to the scheme, host and port of the URL the agent gave (Shop3 is `http://shop:8082`; the host alone would be port 80) and reuses the seller client: no redirects, no proxy, 1 MiB cap, ten seconds.
- **The stored row is keyed on the host name and port the fetch went to, shared by every agent, and fresh for one hour.** It is public seller data, so it has no owner column. The port is the one in the URL, or 80 for `http` and 443 for `https` when none is written. Two sellers on the same host name on different ports, or on the same host name over `http` and `https`, have two rows, so naming another port or scheme cannot write the real seller's row. The agent's allowed-seller rules still match on the host name alone (ADR 0014). After an hour the next payment reads the seller again, so a rotated `pay_to` is picked up without anyone editing the database.
- **A seller with no descriptor is allowed by its host alone, and the miss is stored too.** A 4xx answer other than 408 and 429, and a 200 whose body is not a JSON object (a site that answers every path with a page), are stored as an empty row. The sample seller and the other test sellers behave this way, so B4 to B9 are unchanged.
- **A read that fails refuses the payment before anything is written, and stores nothing.** That is a transport error, a 5xx, a redirect, a 408 or 429, or a descriptor with a bad value (a field of the wrong type, a category the rules cannot take, a `pay_to` that is not an address, a merchant ID or API version over 128 characters or with control characters). The reason is `seller_error`, or `processor_unavailable` for a timeout, from the existing HTTP and transport tables, and both are retryable with the same request ID. Failing closed matters because the descriptor is what binds the payee and the delivery address: a seller that has one but cannot be read right now must not be paid on host alone.
- **The descriptor's category goes into check-and-reserve.** A blocked category declines as before.
- **The payee check uses the owner's payee on file for the host and, when there is none, the descriptor's `pay_to`.** A mismatch is `payment_mismatch`, after the reserve and released in the same transaction, as in ADR 0018.
- **NFT delivery.** When the descriptor says the seller takes a delivery address and the request is a POST, the gateway replaces the request body with `{"deliver_to": "<address>"}` and sends the same body on both x402 calls. The address is the owner's `delivery_address`, or the agent's own wallet when the owner has set none. Nothing the model wrote in the body reaches such a seller. For any other seller, and for any other method, the body is sent as the agent wrote it, because the gateway cannot know what that seller reads.

## Considered Options

- **Fail closed on an unreadable descriptor (chosen)** against **fail open, paying on host alone.** Failing open skips the payee and the delivery address exactly when the seller is misbehaving, and an agent would be told nothing. The cost is that a seller with a flaky `/v1/merchant` cannot be paid until it recovers.
- **Read the descriptor when the owner adds the host** against **on the first payment (chosen).** The first needs an outside call inside the idempotency transaction, and it misses `any_seller` agents, which add no host.
- **Cache forever (rejected).** A rotated payee would decline every payment for good.
- **Do not cache a miss (rejected).** Every payment to a seller without a descriptor, which is every seller but Shop3, would cost a second round trip.
- **Ignore `ALLOWANCE_SELLER_HTTP_HOSTS` outside local (rejected)** against **refuse to start (chosen).**
- **Strip `deliver_to` from every body the model writes (rejected).** That edits seller data for sellers the gateway knows nothing about.
- **Replace the body only on the 402 retry (rejected).** Shop3 parses the body on the unpaid call too, so a body with other fields would get a 400 before any offer.

## Consequences

- The first payment to a new host makes one extra GET, and later ones none for an hour.
- A seller whose descriptor answers 5xx is unpayable until it recovers. The agent is told `seller_error` and may retry.
- A gateway outside `local` cannot call a plain-http seller at all. Anything that runs the gateway outside Compose and wants one sets `ALLOWANCE_ENV=local` along with the list.
- A POST to a seller whose descriptor offers delivery always has its body replaced, including a POST that is not a purchase. Such a seller's other POST routes are not reached with `pay_x402`.
- A body that starts with `{` but cannot be read as a descriptor (cut short at the 1 MiB cap, or a field of the wrong type) refuses the payment. Only a body that does not start with `{` is a page that is not a descriptor.
- The descriptor is not owner data, so its queries carry no owner filter, which is a deliberate exception to the rule that every query filters on the owner. An agent can still make the gateway fetch from any host it names, including one its rules do not allow; the row that fetch writes is keyed on that host and port only.

## Revisit if

A second kind of seller descriptor appears, a seller needs more than the delivery address in its body, owners want a different payee than the seller publishes, or the one-hour freshness proves wrong.
