# Reference

The REST API, the agent tools, the settings, the runner and the issuer interface. For what Allowance is and how to start it, see the [README](../README.md). For checks, tests and hosting, see [`development.md`](development.md).

## How a payment works

The two payment paths share the same check-and-reserve step and the same reconciler. The diagrams show the order of the calls in `internal/purchases`.

### Card checkout (`pay_checkout`)

```mermaid
sequenceDiagram
    participant A as Agent (MCP client)
    participant G as Gateway (pay_checkout)
    participant S as Shop (checkout session)
    participant P as Payment provider
    participant D as Postgres
    A->>G: pay_checkout(shop_url, checkout_session_id)
    G->>S: GET /v1/merchant (cached for an hour)
    G->>G: check the agent has a card link
    G->>D: check the owner's checkout profile is complete
    G->>S: GET /checkout_sessions/ID
    G->>G: the provider must be on the operator's list
    G->>D: reserve the total in USD micros (rules and daily limit)
    G->>D: the agent is still active and unexpired
    G->>S: POST /checkout_sessions/ID (buyer, fulfillment_details.address, purchase key)
    G->>S: GET /checkout_sessions/ID (ready, same total, handler and merchant)
    G->>D: the agent is still active and unexpired
    G->>P: one-time token for this merchant, session, amount, 4m30s
    G->>D: store the sealed token, purchase paying (the agent is active)
    G->>S: POST /checkout_sessions/ID/complete (token, purchase key)
    G->>D: record approved or declined, activity row
    G-->>A: status, reason, retryable, payment_ref
```

**Confirmation.** When the owner's confirm setting asks for it, the purchase waits after the merchant check and before the profile is sent: nothing goes to the shop or the payment provider, and `pay_checkout` answers `awaiting_confirmation` for the same session until the owner confirms or rejects it or the wait ends. A card purchase waits for the shorter of `ALLOWANCE_CONFIRM_SECONDS` and 10 minutes, because the shop's session lives 15. After a confirm the gateway checks that the agent is still active (`agent_frozen`, `agent_expired`, ADR 0096), then the card link, the issuer's sync and the profile again (`no_funding_source`, `processor_unavailable`, `profile_incomplete`), reads the session again, sends the profile, and reads it once more: a changed total, merchant, handler or provider, or a session that can no longer be paid, declines as `seller_terms_changed`. When the wait ran out, the next call on the same session makes a new attempt (ADR 0090).

A decline maps the card response code to one of the same reasons the rules use. After a retryable decline, the next call on the same session makes a new attempt (ADR 0036). A shop refund is read back by polling, not by a call from the shop (ADR 0046).

**Checkout profile.** Every card checkout ships goods, so each owner keeps one checkout profile: name, email, optional phone, two address lines (the second optional), city, region, postal code and a two-letter country. The owner edits it on the Profile page or with `PUT /v1/profile`. While a required field is empty, `pay_checkout` answers `profile_incomplete`, not retryable, with the missing fields named, before the session is read and before any card or token. With a complete profile, the gateway sends it to the shop as the ACP `buyer` and `fulfillment_details.address` only after the reservation, so a seller the owner did not allow, or a frozen agent, never receives it. The update is keyed by the purchase ID, and the session is read again before the token. The model never sees or sends the address: `get_budget` shows only `on_file` and the city and region goods ship to (ADR 0074).

### x402 payment (`pay_x402`)

```mermaid
sequenceDiagram
    participant A as Agent (MCP client)
    participant G as Gateway (pay_x402)
    participant X as Seller (x402)
    participant C as USDC chain
    participant D as Postgres
    A->>G: pay_x402(url, request_id)
    G->>X: GET /v1/merchant (cached for an hour)
    G->>X: request the URL with no payment
    X-->>G: 402 with the price and the payee
    G->>C: read the token's domain (bounded at 5 seconds)
    G->>D: reserve the amount in USDC micros (rules, balance, daily limit)
    G->>G: payee must match the owner's record or the descriptor
    G->>D: the agent is still active and unexpired
    G->>G: sign an EIP-3009 authorization (nonce from the purchase ID)
    G->>D: store the sealed payment, purchase paying (the agent is active)
    G->>X: request the URL again with the payment
    X-->>G: 200 with the seller's reply
    G->>D: store the seller's reply on the paying purchase
    G->>D: settle approved, activity row
    G-->>A: approved, seller_response
```

If the seller never answers the second request, the reconciler reads the token's `authorizationState` after the payment's window and settles the purchase by what the chain says. It never resends a payment. The seller's reply is stored before settlement, so a purchase the reconciler settles keeps it, and an expired purchase's message names a seller refusal (ADR 0068).

**A stopped agent.** Freezing an agent stops every payment it has not sent yet, on both paths (P8). Before it signs, sends the owner's profile or asks for a card token, the gateway reads the agent again, and the statement that moves a purchase to paying refuses one whose agent is frozen, closed or at or past its expiry. Such a purchase is declined with the reason a new one would get (`agent_frozen`, or `agent_expired`; a closed agent's purchase reads `agent_frozen`), not retryable, its reservation released, with one `purchase.declined` event. A purchase confirmed and then stopped is declined the same way, before the seller is asked again. A payment already paying is not stopped: it has been sent, and the reconciler settles it as before (ADR 0096).

**Who holds the wallet.** Each agent's wallet has a custody kind, fixed when the agent is created (ADR 0099). `gateway` is the default: the gateway makes the wallet, seals its key and signs. `owner` uses an address the owner holds: the gateway stores no key for it, so every purchase from the agent waits for a confirmation whatever the rules say, its confirm setting can only be `always`, and withdrawals are refused (`409 wallet_not_gateway_held`). A wallet payment from an owner-held agent is sent only with the owner's own signature (P9, ADR 0100): the owner reads the payment with `GET /v1/purchases/{id}/payment` (EIP-712 typed data, `validBefore` 300 seconds ahead), signs it with their wallet (`eth_signTypedData_v4`) and confirms with `{"valid_before", "signature"}`. Inside the confirm, before the purchase stops waiting, the gateway checks that `valid_before` is 30 to 300 seconds ahead of its clock and that the signature recovers to the wallet over exactly the stored payee, the reserved amount, the purchase's one-time number and that expiry; a signature with a high `s` is refused, because the token would revert. An owner who signs more than 270 seconds after reading is refused and reads the payment again. The accepted signature is sealed with the resume state and never shown by a read, a reply, an event or a log. The payment then reads the seller's offer again (`seller_terms_changed` on a changed amount or payee) and sends the stored signature; one that expired before it could be sent declines as `payment_expired`, retryable, with nothing sent, and the reconciler settles a lost reply by the signature's own expiry. A card purchase from an owner-held agent confirms with no body, as for any agent. `provider` puts the wallet at a custody provider; Coinbase CDP is the one adapter (ADRs 0085 and 0102). Creating a provider-held agent asks CDP for a new account named by the agent's ID, before anything is written, and that account's address becomes the wallet; one agent gets one account, also on a retried or concurrent create. The agent pays unattended and follows its rules, and CDP signs its payments and withdrawals; the chain code checks each signature against the wallet's address. A CDP outage or timeout declines a payment as `processor_unavailable` (retryable, nothing sent) and fails a create with `502 custody_unavailable` and nothing written; CDP's own error text never reaches a log or a reply. Without the CDP settings, or on a hosted gateway, `provider` is `409 custody_not_offered`. The adapter has been tested only against an in-repo fake and has not run against a real CDP account. The faucet, the balance read and refunds need only the address and work for every kind. The signer routes by the key reference, and a request to sign for an owner-held wallet is refused; the demo reset sweeps gateway-held wallets only.

An owner-held wallet's payment, from the park to the payment:

```mermaid
sequenceDiagram
    participant O as Owner (own wallet)
    participant G as Gateway
    participant X as Seller (x402)
    participant D as Postgres
    G->>D: park the purchase, event with the payment to sign (no expiry)
    O->>G: GET /v1/purchases/{id}/payment
    G-->>O: EIP-712 typed data, validBefore now + 300 s
    O->>O: eth_signTypedData_v4 (the browser wallet through the agent page, or any signer)
    O->>G: POST /v1/purchases/{id}/confirm {valid_before, signature}
    G->>D: lock the agent, check the window and the signature, seal it, purchase reserved
    G-->>O: 202
    G->>X: read the offer again (same amount and payee)
    G->>D: store the payment, purchase paying (the agent is active)
    G->>X: request the URL with the owner's signature
    G->>D: settle, event
```

On the agent page the owner's side is `sign.js` (ADR 0101): Sign and confirm reads the payment through the page route `GET /agents/{id}/purchases/{purchase}/payment` (the session cookie is not readable by scripts, so the page calls the API for it), asks the browser wallet (`window.ethereum`) for its account, checks it is the agent's wallet, switches the wallet to the gateway's chain if needed (`wallet_switchEthereumChain`), signs with `eth_signTypedData_v4` and posts the confirm form with `valid_before` and `signature`, which the page passes to the confirm route.

## Design notes

How the safety properties in [AGENTS.md](../AGENTS.md) are met.

- **Check and reserve in one transaction.** `internal/budget` checks frozen, expiry, seller, category, the per-purchase cap, the daily limit and the wallet balance behind the agent's row lock, then reserves the amount. Wallet and card purchases share one daily counter, so an agent cannot get past its limit by mixing sources. A property test runs random concurrent payments against the invariant.
- **Exactly-once payment without trusting the network.** The payment nonce is derived from the purchase ID, so a retry cannot sign a second payment. A reconciler finishes stuck payments by reading the token's `authorizationState` on chain and never resends one. Card completion retries once with the same key, and an unclear result is held, not released.
- **Idempotent REST.** Every POST, PATCH and DELETE takes an `Idempotency-Key`. The key is claimed in the same transaction as the change, a replay returns the first reply, and the same key with a different body is a conflict.
- **Secrets stay sealed.** Wallet keys and issuer secrets are sealed with AES-256-GCM under keys derived from the master key per purpose. Agent keys are stored as SHA-256 hashes and shown once. A secret scan runs over every tool reply, activity row and log line of an end-to-end run.
- **Decline reasons an agent can act on.** A fixed set of reasons, each with a retry flag. Seller and chain text is data and never reaches a reason or a message.
- **The same scenario runs three ways.** Scenario files in `scenarios/` drive the scripted runner, the end-to-end tests and the hosted demo. An LLM runner uses the same tools, and a test checks that the scripted runner, an outside MCP client and the LLM runner (with a fake model) leave the same purchases for the same task.


## The gateway's settings

The gateway reads its settings from the environment. [`env.example`](../env.example) lists them all, with the local values. The main ones:

| Variable | Default | What it does |
| --- | --- | --- |
| `ALLOWANCE_DATABASE_URL` | required | The Postgres database. Migrations run at start, and the gateway exits if it cannot migrate. |
| `ALLOWANCE_HTTP_HOST`, `ALLOWANCE_HTTP_PORT` | `127.0.0.1`, `8081` | Where the gateway listens. The container image listens on all addresses. |
| `ALLOWANCE_JWT_KEY`, `ALLOWANCE_MASTER_KEY` | required, 32 bytes or more | Session signing, and the key that seals wallet keys, issuer secrets and stored replies. Lose the master key and the sealed keys are unreadable. |
| `ALLOWANCE_CHAIN_RPC_URL`, `ALLOWANCE_CHAIN_ID` | local Anvil, `31337` | The chain. The RPC URL may hold a provider key and is never logged. |
| `ALLOWANCE_REAL_MONEY` | none | A comma list of `wallet` and `card`: the payment methods allowed to spend real money (ADR 0087). A chain other than the local chain (`31337`) and Base Sepolia (`84532`) needs `wallet`; a card issuer that moves real money needs `card`. `wallet` on a test chain, `card` with no such issuer, an unknown or repeated word, and any word when hosted are refused; a hosted gateway on any other chain is refused too. On an unknown chain the refusal reads `chain <id> is not a known test chain (31337, 84532); if it holds real money, set ALLOWANCE_REAL_MONEY=wallet`. With a method on, the log says so and every owner page shows a banner that names the methods (`Real money is on for wallet payments.`, `... for card payments.` or `... for wallet and card payments.`). At start-up the gateway asks the node for its chain ID once: a node on a different chain than `ALLOWANCE_CHAIN_ID` refuses to start, and a node that cannot be reached only logs a warning. |
| `ALLOWANCE_TOKEN_ADDRESS` | required | The one token the gateway pays in. |
| `ALLOWANCE_ENV` | `production` | `local` or `production`. Plain-http sellers, an `http` webhook URL, webhooks to private addresses, sellers on private addresses the operator did not list, and the other local-only settings need `local`. |
| `ALLOWANCE_SELLER_HTTP_HOSTS` | empty | Seller host names that may be called over plain `http`. Refused unless `ALLOWANCE_ENV` is `local` (ADR 0032). |
| `ALLOWANCE_SELLER_PRIVATE_HOSTS` | empty | `https` seller host names the operator trusts on a private address, comma separated (names only). Outside `local`, every other seller or shop host an agent names is refused at connect time when it resolves to a private, loopback, link-local, shared or multicast address, and the purchase is declined as `seller_error`; the log names the address, the tool result does not. The payment provider, issuer and chain URLs are the operator's and are not checked (ADR 0098). |
| `ALLOWANCE_ISSUER_<NAME>_URL` | none | The card issuer to offer: the base URL of the issuer adapter `NAME`, such as `ALLOWANCE_ISSUER_DRIZZLE_URL` for Drizzle's accounts API (`DRIZZLE` is the adapter that exists). At most one is set, and a name with no adapter stops the gateway. None set, the gateway runs with wallets only: no card routes, no `pay_checkout` tool, and an agent linked to a card earlier cannot pay by card. |
| `ALLOWANCE_ISSUER_CHECK_SECONDS` | `300` | How often each issuer connection is checked (ADR 0008). |
| `ALLOWANCE_PAYMENT_PROVIDERS` | none | `name=url` pairs: the only places a card may be sent. Unset, no card leaves the gateway (ADR 0036). |
| `ALLOWANCE_CONFIRM_SECONDS` | `900` | How long a purchase waits for its owner's confirmation before it is declined; 60 to 86400 (ADR 0090). |
| `ALLOWANCE_REFUND_CHECK_SECONDS` | `3600` | How often the shops' orders are read for refunds (ADR 0046). |
| `ALLOWANCE_TASK_MAX_STEPS`, `ALLOWANCE_TASK_MAX_SECONDS`, `ALLOWANCE_TASK_MAX_COST` | `30`, `300`, `0.50` | The defaults for a task, and the most an owner may set (ADR 0040). |
| `ALLOWANCE_RELAYER_KEY` | none | The key that pays gas for withdrawals. Unset, withdrawals run only on the local chain, through Anvil's unlocked account (ADR 0045). |
| `ALLOWANCE_CUSTODY_CDP_KEY_ID` | none | The CDP API key's ID. With the two secrets below it turns on provider custody (ADR 0102); the three are set together or not at all, and any of the four CDP settings is refused when hosted. |
| `ALLOWANCE_CUSTODY_CDP_KEY_SECRET` | none | The CDP API key secret: an Ed25519 key, base64 as CDP hands it out. An EC (PEM) API key is refused. A secret: never printed or logged. |
| `ALLOWANCE_CUSTODY_CDP_WALLET_SECRET` | none | The CDP wallet secret: a base64 PKCS#8 P-256 key. A secret: never printed or logged. |
| `ALLOWANCE_CUSTODY_CDP_URL` | `https://api.cdp.coinbase.com/platform` | Where the CDP adapter calls, for tests against a fake: `https` (`http` only when `ALLOWANCE_ENV` is `local`), with no credentials, query or fragment. Set without the secrets, it is refused. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | off | Where spans go (OTLP over HTTP). Every outbound call carries a `traceparent` either way, except webhook sends (ADR 0043, ADR 0091). |
| `ALLOWANCE_HOSTED`, `ALLOWANCE_PUBLIC_URL` | `false`, none | The hosted demo switch. Hosted, the gateway refuses to start with `ALLOWANCE_MODEL_API_KEY` set or without an `https` public URL (ADR 0053), and webhooks are off (the webhook routes answer `503 webhooks_off` and nothing is sent). |
| `ALLOWANCE_SHOP_URL` | none | The shop the agent page's "Run this agent" panel names for an owner's own MCP client; unset, the panel shows no shop line. The panel's gateway URL is `ALLOWANCE_PUBLIC_URL`, else the local address (ADR 0075). |
| `ALLOWANCE_FAUCET_KEY`, `ALLOWANCE_FAUCET_GRANT`, `ALLOWANCE_FAUCET_PER_DAY` | off, `2.00`, `50` | The testnet faucet, on only when hosted and the key is set. Each new agent gets one grant; the UTC day's grants are capped (ADR 0055). |
| `ALLOWANCE_SIGNUP_PER_HOUR`, `ALLOWANCE_LOGIN_PER_HOUR`, `ALLOWANCE_AGENT_RPS`, `ALLOWANCE_AGENT_BURST` | `5`, `20`, `5`, `20` | Rate limits, kept in the process (ADRs 0056 and 0063). See [Rate limits](#rate-limits). |
| `ALLOWANCE_MODEL_*` | none | Read by the LLM runner, not the gateway: see [Runner, CLI and pages](#runner-cli-and-pages). Hosted, the gateway refuses to start with `ALLOWANCE_MODEL_API_KEY` set. |
| `ALLOWANCE_TRUSTED_PROXIES` | none | CIDRs of reverse proxies whose `X-Forwarded-For` the gateway believes. |

Amounts are `int64` micros inside the gateway (1 USD is 1,000,000 micros), with no floats. JSON amounts are decimal strings with a currency. The integers in the balances route's `today` figures are micros too (ADR 0058).

## REST API

The REST contract is [`internal/api/openapi.yaml`](../internal/api/openapi.yaml); `make gen` regenerates the server code from it.

| Route | What it does |
| --- | --- |
| `POST /v1/owners` | Sign up with an email and a password. Public, and limited per client address (`429 too_many_signups`) |
| `POST /v1/sessions` | Log in and get a token that works for 15 minutes. Public, and limited per client address and per email (`429 too_many_logins`) |
| `GET /v1/owners/me`, `PATCH /v1/owners/me` | Read the signed-in owner; set or clear the delivery address (a mixed-case address must carry a valid EIP-55 checksum; lowercase is accepted and stored checksummed) |
| `GET /v1/profile`, `PUT /v1/profile` | Read or replace the owner's checkout profile (`name`, `email`, `phone`, `line_one`, `line_two`, `city`, `region`, `postal_code`, `country`). The reply adds `complete` and the `missing` required fields; with none saved, every field is empty. A partial profile may be saved (ADR 0074) |
| `POST /v1/agents` | Create an agent with a name, rules (`per_purchase`, `daily`, `any_seller`, `blocked_categories`, `allowed_sellers`, and `confirm`: `never`, `always`, or `above` with a `confirm_above` amount; default `always` when the gateway has real money on, else `never`; ADR 0090), an optional expiry and an optional `wallet`: `{"custody": "owner", "address": "0x..."}` makes the owner's address the agent's wallet (lowercase, uppercase or a valid EIP-55 checksum; another agent's address is `409 wallet_address_taken`; `confirm` must be `always` or left out, else `422 confirm_must_be_always`), and `{"custody": "provider"}` makes the agent a new account at the custody provider (ADR 0102): `502 custody_unavailable` with nothing written when the provider does not answer, `409 custody_not_offered` when no provider is configured (ADR 0099). The reply holds its wallet address, its `wallet_custody` and its `alw_` key, shown once |
| `GET /v1/agents`, `GET /v1/agents/{id}` | Read agents with their rules, status and `wallet_custody` (the key prefix, never the key). `?include=balances` adds each agent's balances, read in batches under one 5-second bound (ADR 0058). `GET /v1/agents/{id}` sends an `ETag` over the allowed-seller list (ADR 0071) |
| `PATCH /v1/agents/{id}` | Merge rule changes, replace the allowed sellers, freeze or unfreeze. A change to `confirm` alone does not raise the rules version. An optional `If-Match` with that `ETag` applies the change only while the seller list is unchanged; otherwise `412 precondition_failed` and nothing is written (ADR 0071). For an owner-held agent a `confirm` other than `always` is `422 confirm_must_be_always`. The custody kind never changes |
| `POST /v1/agents/{id}/key` | Rotate the key: the old one stops working at once, and the new one is shown once |
| `DELETE /v1/agents/{id}` | Close the agent: its key stops working, and its rows and wallet key stay |
| `POST /v1/agents/{id}/issuer`, `DELETE /v1/agents/{id}/issuer` | Connect the agent to the owner's issuer card with an `opening_allocation`, or disconnect it. The reply holds the card's last four digits and expiry, never the number |
| `POST /v1/agents/{id}/issuer/allocations`, `.../returns` | Move whole cents from the owner's main balance to the card, or back. The request's `Idempotency-Key` goes on to the issuer, so a repeat moves nothing |
| `POST /v1/agents/{id}/issuer/card` | Replace the card. The number stays sealed in the gateway |
| `GET /v1/agents/{id}/balances` | The wallet (`available`, `reserved`, USDC) and the card (`status`, `available`, `held`, USD, and `last4`), with `spent_today` and `today` (the day's split by source and the declined count, in micros, ADR 0058). A card that cannot be read in 5 seconds is `unavailable`; an unreadable wallet is `503 balance_unavailable` (ADRs 0048 and 0051) |
| `GET /v1/agents/{id}/purchases`, `GET /v1/purchases/{id}` | List an agent's purchases, newest first (`limit` 1 to 100, and an optional `status` that keeps only purchases with that status, `400` for a value that is not a status), or read one with its status, reason, the rule and numbers behind a decline, and the stored detail (never the signed payment) |
| `GET /v1/purchases/{id}/payment` | For a wallet payment from an owner-held agent that is waiting: the payment as EIP-712 typed data for `eth_signTypedData_v4`, with `validBefore` 300 seconds ahead (ADR 0100). `409 purchase_not_waiting` for any other purchase or one no longer waiting, `404` for another owner's, `503 chain_unavailable` when the token's domain cannot be read |
| `POST /v1/purchases/{id}/confirm`, `POST /v1/purchases/{id}/reject` | Answer a purchase in status `awaiting_confirmation` (ADR 0090). Confirm replies `202` with the purchase at once and pays in the background; reject replies `200` with the declined purchase and releases its reservation. `409 purchase_not_waiting` when it is not waiting, its wait (`confirm_by`) has run out or another answer won; confirm is `409 agent_not_active` while the agent is frozen, closed or expired. Confirm takes no body, except for a wallet payment from an owner-held agent, which needs `{"valid_before": <unix seconds>, "signature": "0x<130 hex>"}` (ADR 0100): `422 signature_required` without it, `422 signature_not_expected` for a body on any other purchase, `422 signature_invalid` when the expiry is not 30 to 300 seconds ahead or the signature is not the wallet's over this payment, `400 invalid_request` for a body that is not that object, and `503 chain_unavailable` when the token's domain cannot be read. In every refusal the purchase keeps waiting. Closing an agent rejects its waiting purchases, and the reconciler rejects one that parked after the close |
| `POST /v1/agents/{id}/wallet/withdrawals`, `GET /v1/agents/{id}/wallet/withdrawals` | Withdraw USDC from the agent's wallet to an address, through the relayer (ADR 0045), or list the withdrawals with their status. Owner only, and never an MCP tool. An owner-held wallet is `409 wallet_not_gateway_held`, and nothing is recorded |
| `POST /v1/agents/{id}/tasks`, `GET /v1/agents/{id}/tasks`, `GET /v1/agents/{id}/tasks/{task}` | Queue a task for the agent, or read its tasks. `409 task_open` while one is open Each task has `cost` and `max_cost` (what the AI model cost, USD) and `spent` (what its approved purchases paid, one `{amount, currency}` per currency, `[]` for none; ADR 0073) |
| `POST /v1/agents/{id}/tasks/{task}/stop` | Stop an open task. The agent's next tool call fails |
| `GET /v1/webhook`, `PUT /v1/webhook`, `DELETE /v1/webhook` | The owner's webhook, one for each owner (ADR 0091). `PUT {url}` sets it and replies `{url, secret, created_at}`: the `whsec_` secret is in that reply only, and every `PUT` makes a new one. `GET` replies `{url, created_at}` or `404`. `DELETE` replies `204` and gives up the events still waiting. The URL is `https` (`http` when `ALLOWANCE_ENV` is `local`), with a host, no user info and no fragment. Hosted, all three answer `503 webhooks_off`. See [Webhooks](#webhooks) |
| `GET /v1/events?after=<seq>&limit=<n>` | The owner's purchase events numbered above `after` (default 0), lowest first, `limit` 1 to 100 (default 50). Replies `{events, next_after}`; each event is the webhook body plus its `seq`. Works with no webhook and when hosted. See [Reading past events](#reading-past-events) |
| `GET /v1/agents/{id}/activity`, `GET /v1/agents/{id}/activity/stream` | The activity log, newest first, and the same rows live as server-sent events |
| `PUT /v1/issuer-connections/drizzle`, `DELETE /v1/issuer-connections/drizzle` | Link a Drizzle API client (`client_id` and `client_secret`), or remove the link. The gateway checks the pair and the `sub-accounts` scope before it saves anything (ADR 0034) |
| `GET /v1/issuer-connections`, `GET /v1/issuer-connections/{issuer}` | Read the owner's issuer connections (`active` or `broken`). The secret is never returned |

Every route except sign-up and log-in needs `Authorization: Bearer <token>`. Every POST, PATCH and DELETE needs an `Idempotency-Key` header (1 to 255 visible ASCII characters), except log-in. Repeating a request with the same key and the same body returns the first reply, and the same key with a different body is `409 idempotency_conflict`. Errors look like `{"reason": "...", "message": "..."}`. One owner never sees another owner's agents, purchases, tasks or connections: those IDs answer `404 not_found`. Stored replies are kept for 24 hours (ADR 0026).

### Webhooks

Every purchase ending writes an event in the transaction of the change, and the gateway sends it to the owner's webhook if the owner had one when the event was written (ADR 0091). The types are `purchase.awaiting_confirmation`, `purchase.approved`, `purchase.declined`, `purchase.expired`, `purchase.paid_no_delivery` and `purchase.refunded`. The request is a `POST` of `{"id", "type", "created_at", "data": {"purchase": {...}}}`, never the seller's reply. The `purchase.awaiting_confirmation` event of a wallet payment from an owner-held agent also has `data.purchase.payment`: `from`, `to`, `value` (token base units, a string), `nonce` (`0x` and 32 bytes), `token`, `chain_id`, `domain` (`name`, `version`) and `valid_before_max_seconds` (300), everything the owner signs except the expiry, which the signer sets; no other event carries it (ADR 0100). The request has these headers:

- `Allowance-Signature: t=<unix seconds>,v1=<hex>`, where the hex is the HMAC-SHA256 of `<unix seconds>.<body>` keyed with the secret exactly as shown (the `whsec_` text included). The time is the moment of the send, so a retry has a new one.
- `Allowance-Event-Id` and `Allowance-Event-Type`, which are not signed.

A receiver should reject a `t` more than 5 minutes old, compare the HMAC in constant time over the exact bytes received, and ignore an event ID it has seen: delivery is at least once. Any reply that is not 2xx (a redirect too: none is followed) or a failed connection is retried, 1 minute, 5 minutes, 25 minutes and 2 hours after the previous attempt, then every 6 hours; no attempt is made more than 24 hours after the event, and the event is then given up. The events of one purchase are sent in the order they were written (their `seq`, not their `created_at`, ADR 0097), so a later one can wait behind a failing earlier one; one that passes 24 hours is given up and stops holding the later ones back. At most 8 sends run at once, and at most 2 at once for one owner (a limit of each gateway process, not shared between gateways). A send times out after 10 seconds, uses no proxy and carries no trace header.

#### Reading past events

`GET /v1/events?after=<seq>&limit=<n>` returns the owner's events, webhook set or not and hosted too (ADR 0097): `{"events": [{"seq", "id", "type", "created_at", "data": {"purchase": {...}}}], "next_after"}`, the same `data` as the webhook body. `seq` is an order with gaps, never a count. Send `next_after` as the next `after`. A number is handed out when the event is written, not when it commits, so `next_after` never moves past an event younger than ten seconds: the page can show such an event and show it again on the next read, so ignore an event ID already seen. `allowancectl events list [--after N]` prints a page and the `--after` for the next one.

Outside `ALLOWANCE_ENV=local` the gateway refuses to connect to a webhook that resolves to a loopback, private, link-local, shared (`100.64.0.0/10`), multicast, unspecified, site-local, IPv4-compatible, benchmarking or reserved address, or to a NAT64, 6to4 or Teredo range, checked on every connection. The URL and the secret are never logged or put in a span.

### Rate limits

Rate limits are in the gateway's process (ADR 0056). Sign-up is limited per client address. Each agent's calls on `/mcp` and `/runner/*` are limited by agent ID once its key is accepted, so an unknown key gets `401` first. A refusal is `429` with `Retry-After` in seconds. The client address is the connection's peer, unless the peer is in `ALLOWANCE_TRUSTED_PROXIES`; then it is the rightmost `X-Forwarded-For` address that is not itself trusted. The limiters assume one replica: a restart forgets them. Local Compose raises the limits, because every test shares one address.

## The agent tools (MCP)

Agents connect to `/mcp` over Streamable HTTP with their own key as the bearer token (`Authorization: Bearer alw_...`). It is not part of `/v1`, and it takes no owner token or `Idempotency-Key`. A missing, unknown, rotated or closed key is `401`, before any MCP message is read. A frozen or expired agent still connects and is declined later, with a reason. The server keeps no session, so a rotated key stops working on the next call (ADR 0019).

| Tool | Input | Returns |
| --- | --- | --- |
| `get_budget` | none | Both balances and the rules. `wallet`: the address, the available and reserved USDC. `card`: `{"connected": false}` until an issuer is linked; then `connected`, `status` (the link's status, `broken` when the owner's key pair was rejected, or `unavailable` when the issuer did not answer in 5 seconds), `available` and `held` in USD. `rules`: the cap, the daily limit, what was spent today, the allowed sellers, blocked categories, expiry and frozen. `profile`: `on_file` (the owner's checkout profile is complete) and `ships_to` (`"<city>, <region>"`, only when on file); never the address |
| `pay_x402` | `url`, `request_id`, optional `method` and `body` | `approved`, `declined` with a reason and a retry flag, `paid_no_delivery`, `expired`, `pending`, `free` or `awaiting_confirmation` (the owner has to confirm the purchase: call again with the same `request_id`). The seller's reply is in `seller_response`, cut at 32 KB. There is no amount, payee or address input. A `request_id` reused for a different url, method or body is a tool error (ADR 0067) |
| `pay_checkout` | `shop_url`, `checkout_session_id` | The same statuses, plus `refunded` on a replay of a session the shop refunded, with the shop's `order_id` and `payment_ref`. `profile_incomplete` (not retryable) while the owner's checkout profile lacks a required field. `awaiting_confirmation` while the owner has to confirm the purchase: call again for the same session. There is no amount, merchant, card, provider or address input |
| `list_purchases` | optional `limit` (1 to 50, default 20) | The agent's own purchases, newest first |
| `start_task` | `goal` (1 to 4000 characters) | The owner's queued task if there is one, else a new task with the goal. Calling again returns the same task. Not a step |
| `finish_task` | `summary` (at most 4000 characters) | The task, ended `done` |

Before the first call to a host, `pay_x402` reads the seller's `GET /v1/merchant` and keeps it for an hour (ADR 0032). The descriptor's category goes through the blocked-category rule. Its payee must match the 402 offer, unless the owner has a payee on file for that host. For a seller that offers NFT delivery, the gateway writes the POST body itself: the owner's delivery address, or the agent's wallet when none is set. A seller with no descriptor is paid on its host alone, and one whose descriptor cannot be read is refused (`seller_error`, retryable).

Seller text is data. The tool descriptions say so, and nothing the gateway writes in a message or reason contains it (ADR 0050).

To connect Claude Code, Claude Desktop or another outside client, with the key kept in an environment variable and not in a file, see [`docs/clients.md`](clients.md).

## Tasks and the activity log

A task groups an agent's tool calls under one goal and one set of limits (ADRs 0040 and 0049). MCP keeps no session, so a task is found by the agent's key. An agent has at most one open task (`queued` or `running`), held to one by a unique index.

- **Opening one.** The owner queues a task, and a runner claims it, or the agent calls `start_task`. The agent may open its own only when it has no task, or its last one ended `done`.
- **The gate.** One SDK middleware sits in front of every tool call, so a call the SDK refuses also counts. Each call but `start_task` is one step, taken by one conditional update, so twenty calls at the limit cannot pass it. A spent task ends `limit_reached`. After `stopped`, `failed` or `limit_reached`, only `start_task` can run again, and only for a task the owner queued, so the model cannot undo a stop.
- **Limits.** Steps count tool calls. Time runs from the first call, and a sweep ends overdue tasks. Cost comes only from the runner's reports.
- **The activity log.** One row per tool call and one per change to a task. Every row passes one redaction function, which replaces keys, JWTs, bearer tokens, Luhn-valid card numbers and the values of fields such as `client_secret`, the address lines, postal code, phone and email with `[redacted]`. A trigger refuses `UPDATE`, `DELETE` and `TRUNCATE` on the table, also for its owner (ADR 0041).
- **The live stream.** `GET /v1/agents/{id}/activity/stream` is server-sent events, read by polling once a second, and it resumes with `Last-Event-ID`. Each poll re-reads the two seconds before the newest row it sent and skips rows already sent, so a row that commits after a newer one still arrives, once (ADR 0069).

The runner routes take the agent key as the bearer token and sit outside `/v1`, as `/mcp` does:

| Route | Body | Reply |
| --- | --- | --- |
| `POST /runner/tasks/claim` | `{}` | `200` with the agent's queued task, now `running`. `404 not_found` when nothing is queued |
| `POST /runner/tasks/{task}/steps` | `{"cost_micro": <0 to 10^12>, "note": "<at most 500 characters>"}` | `200` with the task. A report that reaches the cap answers `"status": "limit_reached"`, which is the runner's signal to stop |
| `GET /runner/purchases/{id}` | none | `200` with `{"id", "status", "confirm_by"}` for one of the agent's own purchases; `404 not_found` for any other. A read: no step, no cost, no idempotency key (ADR 0104) |

## Runner, CLI and pages

- **Pages** (ADR 0020, ADR 0051, ADR 0052, ADR 0076). `/signup`, `/login`, `/agents`, `/wallets`, `/connections` and `/profile` work without JavaScript, but `/profile`, the card well, the Card columns, every other card element and the issuer part of `/connections` exist only when the gateway offers a card issuer: with none, the pages are wallet-only, `/profile`, the issuer link routes and the card forms answer 404, `/connections` holds the webhook alone, and nothing names Drizzle (with one, the pages use its label); htmx (vendored, no CDN) only makes navigation smoother. The session token is kept in an HTTP-only, `SameSite=Strict` cookie. The agents page creates agents, and the agent key and wallet address appear once. Each agent's page (`/agents/{id}`) shows the wallet and card balances, a Today strip with what is left of the daily limit and an "i" that explains it, the rules, the tasks, the purchases with the reason for each decline, and the live activity log. A "Waiting for your confirmation" panel above the purchases lists each purchase awaiting the owner (read by status, so one older than the agent's newest 100 purchases still shows) with the time left and Confirm and Reject buttons (the same API calls as the REST routes, so a confirm starts the payment the same way); when the live log shows a purchase event the page offers a reload link and does not reload by itself. The rules form and the create form set when the agent asks first (never, always, or above an amount). The create form also chooses who holds the wallet: a new wallet the gateway holds, or the owner's own wallet by its address (ADR 0099); an owner-held agent's rules form offers Ask me first as always only, the agent page and the Wallets page name the custody kind, and the pages have no withdrawal form for any wallet. For a wallet payment of an owner-held agent the waiting panel's button is Sign and confirm, which has the owner's browser wallet sign the payment (ADR 0101, above); a wallet the script cannot use (none, the wrong account, a refusal) is a sentence in the panel, and with no browser wallet the panel names `allowancectl purchase payment` and `purchase confirm`. Reject needs no signature. The owner can edit the rules, freeze, rotate the key, give a task, stop a task, connect the agent's Drizzle card with an opening amount, move money onto the card or back, and close the agent. The connections page shows the linked Drizzle account, the agents whose card runs through it and the total in the agents' USDC wallets; on a gateway that is not hosted it also has a Webhook section with the address and when it was set, a form that sets or replaces it (the new secret shows once, on the page that answers the form) and a Remove button, and a hosted gateway has none (ADR 0105), and every signed-in page shows the owner's email in the rail (ADR 0072). The Profile page edits the checkout profile and lists what is still missing, and each agent's page says where goods ship, or that goods purchases are declined until a profile is added (ADR 0074). The read-only Wallets page lists each agent's USDC wallet with its full address and its card balance, with the total the read wallets hold; it adds no figure the other pages do not show, and funding stays a transfer to the address (ADR 0076). The pages call the REST API in process, so they can do nothing the API refuses. The scripts are static files served by the gateway (htmx, the copy buttons, the live log and Sign and confirm), and they work under a strict content security policy that allows no inline script and no other origin.
- **`allowancectl`** (`go run ./cmd/allowancectl`) manages agents from a terminal, with `ALLOWANCE_OWNER_EMAIL`, `ALLOWANCE_OWNER_PASSWORD` and `ALLOWANCE_GATEWAY_URL` (default `http://127.0.0.1:8081`): `signup`, `agent create --name N --per-purchase 1.50 --daily 10.00 [--seller host] [--any-seller] [--expires-in 24h] [--custody owner --wallet-address 0x...]`, `agent list`, `agent freeze|unfreeze <id>`, `agent allow-seller <id> <host>` (conditional on the list it read, re-read and retried once if another edit landed first), `agent withdraw <id> <to-address> <amount> [--key K]`, `agent withdrawals <id>`, `webhook set <url>` (shows the secret once), `webhook show` and `webhook remove`, `events list [--after N]` (purchase events by number, and the `--after` for the next page), `purchase confirm <id>` and `purchase reject <id>`, `purchase payment <id>` (prints the payment an owner-held wallet signs, as typed data) and `purchase confirm <id> --valid-before N --signature 0x...` (sends the owner's signature; both flags or neither), and `fund <wallet> <amount>`, which mints mock USDC on the local chain and is for the demo only. `quickstart` is for the demo only too: it needs no owner email or password, makes a new owner (`quickstart-<8 hex>@example.com` with a random password) and an agent `quickstart` ($1.50 per purchase, $10.00 a day, seller `seller`), mints it 5.00 test USDC (`ALLOWANCE_CHAIN_RPC_URL`, default the local Anvil) and prints the owner's login, the agent key once and the `claude mcp add` command built on `ALLOWANCE_PUBLIC_URL` (default the gateway URL). `docker compose run --rm --build quickstart` runs it inside the Compose network.
- **Scripted runner** (`go run ./cmd/runner --brain=script --scenario=scenarios/b4.yaml`, ADR 0025). A scenario file lists agents (rules, funds, frozen, expiry) and steps: MCP tool calls with the results they must produce, `fault` steps that pause a Compose service, and `wait` steps. The runner creates and funds the agents, calls the tools with each agent's own key, and fails at the first step whose result differs.
- **LLM runner** (`ALLOWANCE_AGENT_KEY=alw_... ALLOWANCE_MODEL_API_KEY=... go run ./cmd/runner --brain=llm`, ADRs 0042, 0089 and 0103). It claims the agent's queued task, opens the gateway's `/mcp` and any `--seller-mcp name=url` servers, and lets a model pick the tool calls. Text from a seller is marked as data. The model never supplies a payee, amount or address. Each turn's cost is reported to the gateway, and the runner stops before a turn whose worst case could pass the task's cost cap. A turn whose provider reports no token counts is reported at its worst case and ends a priced run, because the cap could not be kept. Two providers: Anthropic's Messages API (the default, `claude-sonnet-5-5`, at a fixed address) and any server that speaks OpenAI's Chat Completions format (OpenAI, OpenRouter, Gemini's compatible endpoint, a local model server), at the base URL the operator sets. Errors from either are fixed sentences: no provider text or key reaches the output. When a pay tool answers `awaiting_confirmation`, the runner does not go back to the model: it reads the purchase every five seconds through `GET /runner/purchases/{id}` until the status changes, the confirmation deadline passes, or 30 seconds before the task's time limit, then repeats the same call once (one step) and gives the model that result. A result still waiting says the owner has not answered, and the model is told to finish and say so. With less than 30 seconds left it does not wait. The wait costs no model turn (ADR 0104). An operator who uses confirmations with this runner should set `ALLOWANCE_TASK_MAX_SECONDS` above `ALLOWANCE_CONFIRM_SECONDS`, or a confirmation that takes the whole wait ends the task first. The runner starts on any self-hosted gateway, and refuses when `ALLOWANCE_HOSTED` is set (before it reads any key) and when `CI` is set. Its settings, read from the shell:

  | Setting | Default | Meaning |
  | --- | --- | --- |
  | `ALLOWANCE_AGENT_KEY` | required | The agent's key. |
  | `ALLOWANCE_MODEL_PROVIDER` | `anthropic` | `anthropic` or `openai` (Chat Completions). |
  | `ALLOWANCE_MODEL_BASE_URL` | none | Required for `openai`, refused for `anthropic`. The base with its version, such as `https://api.openai.com/v1`; requests go to `<base>/chat/completions`. `https`, or `http` only for `localhost` or a loopback address, with no user info, query or fragment. |
  | `ALLOWANCE_MODEL_API_KEY` | required | The provider's key. Optional when the base URL is a loopback address. |
  | `ALLOWANCE_MODEL_NAME` (or `--model`) | `claude-sonnet-5-5` | The model. |
  | `ALLOWANCE_MODEL_INPUT_PRICE`, `ALLOWANCE_MODEL_OUTPUT_PRICE` | none | US dollars per million tokens, as decimal strings such as `2.50`, at most `10000`. Both or neither. A set price replaces the built-in table, which knows only `claude-sonnet-5-5`. With no price and a model the table does not know, the runner refuses, unless the base URL is a loopback address, where the price is zero. The cost cap is only as right as these prices. |

  Tests use a scripted fake model and fake provider servers, never a key.
- **Scenario files** ([`scenarios/`](../scenarios)). [`b4.yaml`](../scenarios/b4.yaml) (a $5 wallet, a $1.50 seller), [`b5.yaml`](../scenarios/b5.yaml) (the rules), [`b6.yaml`](../scenarios/b6.yaml) (one request ID pays once), [`b7.yaml`](../scenarios/b7.yaml) (a hostile seller), [`b8.yaml`](../scenarios/b8.yaml) (one task, three brains, the same purchases), [`b9.yaml`](../scenarios/b9.yaml) (a seller down, the chain down, a payment that expires), [`b10`](../scenarios/b10.yaml) to [`b21`](../scenarios/b21.yaml) (the card scenarios, with `issuer`, `owner`, `check` and `session` steps), [`b25.yaml`](../scenarios/b25.yaml) (a purchase that waits for the owner: confirmed, rejected, expired; `make test-e2e` sets `ALLOWANCE_CONFIRM_SECONDS` to 60 for its stack, and a plain `make up` stack, at 900, does not pass it), [`b26.yaml`](../scenarios/b26.yaml) (purchase events delivered to a webhook and their signature checked, with `owner: {webhook}` and `delivery` steps), [`b27.yaml`](../scenarios/b27.yaml) (an owner-held wallet: the harness makes a throwaway key, and the `sign_confirm` step reads the payment, signs it and confirms; `refused:` expects the gateway to refuse a confirm or a `withdraw` step with a reason code), [`b28.yaml`](../scenarios/b28.yaml) (a provider-held wallet paying unattended; the `provider: {signs: N}` step counts the fake provider's signatures for the agent's wallet in the sample seller's log), [`nft.yaml`](../scenarios/nft.yaml) (two NFTs from Shop3), and [`demo.yaml`](../scenarios/demo.yaml) and [`demo-hosted.yaml`](../scenarios/demo-hosted.yaml) (the demo agents; the hosted one has no `fund:` line and waits for the faucet grant).
- **Hostile seller and the secret scan** (ADR 0050). The sample seller also serves paths that attack the buyer: `/hostile/payee/{id}` names another payee, `/hostile/note/{id}` adds an instruction to pay more, and `/hostile/upsell/{id}` answers 402 for ten times the price. [`b7.yaml`](../scenarios/b7.yaml) runs all three. `POST /hooks/{name}` is a webhook receiver that logs each delivery (its signature, event ID and type headers and the body) for B26. `/platform/...` is a fake Coinbase CDP (`internal/wallet/cdp/cdpfake`) for B28, on only when `SELLER_CDP_KEY_ID`, `SELLER_CDP_KEY_SECRET` and `SELLER_CDP_WALLET_SECRET` are set, which `deploy/compose/compose.custody.yml` does with the same throwaway keys it gives the gateway (`make test-e2e` layers it; the default stack does not have it). It logs one `cdp fake signed` line per signature, naming the account and nothing else. `internal/secretscan` looks for exact known secrets and for `alw_` keys, JWTs and Luhn-valid card numbers; a finding gives the source and the kind, never the value.

### Run an agent from your own Claude

Any agent can be run by the Claude Code on your machine, so the gateway needs no model key (ADR 0075). The agent's page has a "Run this agent" panel with the commands below filled in for this gateway:

1. Create the agent and keep its key: it is shown once, at creation, and Rotate key makes a new one and stops the old. The panel never shows it.
2. Give the agent a task, choosing "An outside client", or skip this and let Claude pick its own goal.
3. In your shell run `claude mcp add --transport http allowance <gateway>/mcp --header "Authorization: Bearer <your agent key>"`, with the gateway's address from the panel (`ALLOWANCE_PUBLIC_URL`, else `http://127.0.0.1:8081`). To let Claude browse the shop, add its MCP server too: `claude mcp add --transport http shop3 <shop>/mcp` (the panel shows this line when `ALLOWANCE_SHOP_URL` is set).
4. Start Claude Code and paste the prompt the panel shows while a task is queued: "Call start_task, do the task it returns using the shop tools and pay_checkout, then call finish_task with a summary."

The gateway checks the agent's key and rules on every call, as for any outside client, and a task you drive from your own Claude reports no model cost. claude.ai connectors and Claude Desktop need MCP sign-in (OAuth), which is deferred. The [client guide](clients.md) has the other setups.

## The issuer interface

`internal/issuer` is the one interface the gateway uses to talk to a card issuer (ADR 0028): `Verify`, `Account`, `Onboard`, `Balance`, `Allocate`, `Return`, `SyncRules`, `Freeze`, `ReplaceCard` and `Offboard`. Amounts are micros; the adapter rounds rules to whole cents at the issuer's boundary.

- `internal/issuer/drizzle` is the Drizzle adapter (ADRs 0037 and 0047). Each agent is a sub-account at Drizzle, whose `reference` is the gateway's agent ID, and the API client needs the `sub-accounts` scope. It caches a client-credentials token and drops it on any `401`. Its errors are fixed sentences, never a reply body.
- `internal/issuer/fake` is an in-memory issuer in Drizzle's shape, with test hooks. `cmd/fakeissuer` runs it as a container for the end-to-end tests. `internal/issuer/issuertest` is the suite every implementation must pass.
- `internal/links` connects an agent to its owner's issuer card (ADR 0035). The gateway commits a freeze, a rule change, a close or a disconnect first, and the issuer is told after the commit. A 30-second loop retries anything that did not land, and a card payment waits until the issuer is in step. Connecting commits a `pending` link before the issuer is called, and nothing reads a pending link as a link; a job every minute finishes pending links older than 30 seconds with the same body, and after 10 failed attempts logs the agent ID and leaves the owner's repeat to finish it (ADR 0070).
- `internal/connections` runs the background check, which marks a connection `broken` on a `401` or a missing scope and leaves it alone on an outage (ADR 0034).
