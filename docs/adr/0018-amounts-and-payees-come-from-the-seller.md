---
status: accepted
---

# Amounts, payees and the token come from the seller's offer and the owner's record, never the tool input

Picked by Claude on Denton's delegation, 2026-12-05.

`pay_x402` takes a URL, a request ID and, optionally, a method and a body. It takes no amount, no payee and no address. This ADR fixes where those come from, what the gateway will call, and the order of the steps that make a payment safe to retry. The code is `internal/purchases` (`Service.Pay`, the seller client, settlement, the `Reconciler`), with `internal/budget`'s `CommitIn` and `ReleaseIn` and `internal/wallet`'s `AuthorizationUsed`. ADR 0016 fixed the wire format and the signing; ADR 0015 the rules.

## Decision

- **What the agent supplies.** A URL, a request ID (1 to 255 printable ASCII characters, no space), a method (empty means GET, else GET, POST, PUT, PATCH or DELETE) and a body of at most 64 KiB, sent as `Content-Type: application/json`. A URL is at most 2048 bytes, has no user information, and its host must pass `agents.NormalizeHost` (a DNS name, no IP literal). Anything else is `ErrInvalidInput` and nothing is sent or written.
- **What the seller and the owner supply.** The amount, the payee and the asset come from the seller's own 402 offer, checked against the gateway's configured network and token, and the payee is compared with the owner's record (`allowed_sellers.payee_address`) when there is one. The model never supplies them. Sellers need only follow x402 v2: the first `exact` option on the configured network and token with the EIP-3009 transfer method is taken, as in ADR 0016.
- **Plain `http`.** `https` is the default. `http` is allowed only when `URL.Hostname()` is in `ALLOWANCE_SELLER_HTTP_HOSTS`, a comma list of host names (default empty, not a secret, each checked with `agents.NormalizeHost`; the port stays in the URL and out of the match). Compose sets it to `seller`, the sample seller's name. There is no implicit `localhost`.
- **No redirects, bounded reads.** The client returns a 3xx as the seller's reply and follows none (a seller must not choose where the gateway sends a signed payment). The first call has 10 seconds; response headers are capped at 64 KiB; at most 1 MiB of a body is read; the stored copy is cut at 32 KB and kept as UTF-8 text, else base64 with an `encoding` field. A reply with a NUL byte is stored as base64, because Postgres JSON cannot hold one. The client also ignores `HTTP_PROXY` and `HTTPS_PROXY`, because a proxy would see every signed payment.
- **The steps, and what each writes.**
  1. A stored purchase for (agent, request ID) answers at once, or is waited for (below).
  2. The first call, with no payment. A transport failure is `seller_error` or, for a timeout, `processor_unavailable`, with no row. A reply that is not 402 comes back as `free`, with no row. A 402 whose `PAYMENT-REQUIRED` does not parse, or that has no usable option, is `seller_error`, with no row.
  3. The token's domain is read, so a chain outage shows before anything is stored.
  4. `budget.Reserve` with the option's amount. A balance that cannot be read is `processor_unavailable` with no row; a rule decline is stored and replayed (ADR 0015). A caller that cancelled gets its own context error.
  5. **The payee check comes after the reserve**, so the decline is recorded and replays: if the owner's record has a payee and it differs from the offer's (compared without case), one transaction moves the purchase from `reserved` to `declined` (reason `payment_mismatch`, rule `payee`) and releases the reservation.
  6. The authorization is signed (a refusal is `seller_error`, any other failure `unknown`; both release in the same shape as step 5). Then **one transaction** seals the signed payment (AES-256-GCM, additional data `purchases:<purchase ID>`, key from `ALLOWANCE_MASTER_KEY` with the purpose "signed payments"), stores it, adds the non-secret record `{"payment": {from, to, nonce, valid_before}}` to the purchase's detail and moves it from `reserved` to `paying`. Zero rows changed means the reconciler took it, and nothing is sent. A caller that left before this point is not a fault: the purchase stays `reserved`, the answer is `pending`, and the reconciler expires it. **The second request is built only after this transaction commits.**
  7. The second request carries `PAYMENT-SIGNATURE`. It may run until the signed window ends plus 5 seconds.
  8. Settlement: a 2xx reply with a successful `PAYMENT-RESPONSE` and a transaction hash of `0x` and 64 hex digits approves the purchase. Anything else, or no reply, asks the token (`authorizationState`) whether the nonce was spent. Spent: the money moved, so the purchase is `paid_no_delivery` (`approved` if the reply was a 2xx whose header could not be read) and the reservation is committed. Unspent and the window plus ten seconds has passed: `expired`, released. Unspent and still inside: the caller polls every second. A token that cannot answer leaves the purchase `paying` and the caller gets `pending`.
  9. The answer is built from the stored row (ADR 0017).
- **The ten second slack.** The token accepts a payment while `block.timestamp < validBefore`, and the chain's clock may run behind the gateway's. Expiring only ten seconds after `validBefore` means a payment the chain still accepts is not released as unused. A chain clock more than ten seconds behind would break this. The opposite skew is not covered either: a chain whose clock is ahead by more than the signed window (60 seconds) refuses every payment, which then expires unused and is released, so no money is at risk. Anvil gives every block a later timestamp than the one before, so a burst of blocks (each mint and transfer is one) leaves its clock ahead of the host's; the integration tests start their clock at the chain's head time for that reason.
- **Money moves, then the cache is dropped, then the reservation commits.** `Chain.Invalidate` runs before `CommitIn`, as ADR 0015's read order requires, and a test checks the reservation is still `reserved` at that moment.
- **Compare-and-set and locks.** Every status change is `update ... where status = <old>` in one transaction with the reservation change: the purchase first, then the reservation, then the counter (`budget.CommitIn` and `ReleaseIn` run on the caller's queries). `Reserve` takes the agent row, then the counter rows, then inserts, so the two orders cannot meet in a cycle. `Pay` and settlement never take the agent lock and hold no pool connection across an HTTP or RPC call. Two settlers (the caller and the reconciler, or two reconcilers) end with one winner; the loser reads the row. Every write after the payment is signed ignores the caller's cancellation and has a 5 second limit, so a caller that leaves changes nothing and is answered `pending`.
- **Waiting.** A call that finds a purchase in `reserved` or `paying` (a duplicate, or a lost race) polls it every second, with no connection held between polls, until it is settled, the caller leaves, or 75 seconds pass; then it answers `pending`.
- **The reconciler** runs every 30 seconds over `x402` purchases that are `reserved` or `paying` and untouched for 10 seconds (at most 100 per pass). A `reserved` purchase older than 2 minutes is expired and released. A `paying` one waits until `valid_before` plus ten seconds, then is settled by reading the token. It never sends a payment. A purchase that fails is logged and the rest go on.
- **Known limits.**
  - A body or URL the agent changes under the same request ID is not noticed: the stored result wins.
  - There is no guard against private addresses on outgoing calls. `http` reaches only the listed hosts, but an `https` seller on a private address is not blocked. This is a testnet portfolio project with no hostile network; a production gateway would add a dialer that refuses private ranges.
  - The seller's reply is untrusted data and a success header is believed: a seller that lies about settling only shortchanges itself, since the token has already moved (or not moved) the money.
  - `updated_at` mixes two clocks: `InsertPurchase` uses the database's `now()`, while `MarkPurchasePaying`, `FinishPurchase` and the reconciler's cut-off use the gateway's. Skew between the two hosts shifts the reconciler's 10 second and 2 minute windows by that much.
  - A purchase the reconciler expires from `reserved` was never signed, yet its message reads "The signed payment was not used in time and has been cancelled."
  - The delivery address rule and the seller descriptor are epic A3's.

## Considered Options

- **`ALLOWANCE_SELLER_HTTP_HOSTS` as the one way to allow `http` (chosen)** against **a mode flag (`local`) that allows `http` to `localhost` and the listed hosts** and **implicit loopback.** A flag adds a second switch to get wrong and an implicit `localhost` lets a seller URL reach a service on the gateway's own host. Rejected both: one explicit list, empty by default.
- **Payee check before the reserve.** Rejected: the decline would write nothing, so a replay would repeat the work and could answer differently if the owner's record changed in between.
- **Reconciler resends the stored payment.** Rejected: it adds a second way to pay. The reconciler only reads the chain and writes the outcome, so it cannot pay twice.
- **Expire at `validBefore` exactly.** Rejected for the clock skew above.
- **Follow redirects.** Rejected: the redirect target is chosen by the seller, after the agent's URL was checked.
- **Hold one transaction open from the reserve to the settlement.** Rejected: it would hold a connection and the agent lock across HTTP and RPC calls.

## Consequences

- The agent tool that wraps `Pay` has no field for an amount, a payee or an address, and cannot be talked into one.
- The signed payment is stored sealed. No query written for the pay flow, the reconciler or the purchase routes selects it, and those routes build their replies from a row type that does not have the column. The rules service's older queries (`select *` and `returning *` on `purchases`) still load the sealed bytes into memory, and nothing there returns them.
- The last reserved routes, the two purchase reads, are built, so the `not_implemented` reason and the 501 responses that ADR 0021 listed no longer exist in the contract. ADR 0021 stays as the record of the skeleton.
- Anything that runs the gateway outside Compose and wants `http` sellers sets `ALLOWANCE_SELLER_HTTP_HOSTS`.
- No new dependency: `net/http`, `go-ethereum` (ADR 0014 and 0016) and the existing keystore.
