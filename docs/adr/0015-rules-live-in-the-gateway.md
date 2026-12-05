---
status: accepted
---

# Rules live in the gateway; an issuer's limits are a second layer

Picked by Claude on Denton's delegation, 2026-12-05.

Every payment, whichever source pays, is checked against the owner's rules by the gateway before any money moves. A connected issuer checks the same rules again for card payments, so a drift between the two can only make a payment fail, never pass. This ADR fixes how the gateway check works. It is `internal/budget` (the service) and `internal/reasons` (the eleven reasons and their retry flags). No route, wallet or x402 code is part of it: the pay flow calls the service, and the wallet supplies the balance reader.

## Decision

- **Check and reserve is one transaction behind the agent row lock.** `Reserve` opens one transaction, locks the agent row (`for update`), reads the rules and decides, then writes the purchase and its reservation and commits. All queries go through that transaction, never a second pool connection. The lock serialises one agent's payments, and it is the same lock `PATCH` and key rotation take, so the rules a payment reads are consistent. The order of checks is: agent state, a replay of the same request, frozen, expired, allowed seller, blocked category, per-purchase cap, daily limit, wallet funds.
- **The daily update is conditional and cannot overflow.** One statement raises the day's counter only when `used_micro <= limit - amount`, which means the same as `used_micro + amount <= limit` without an addition that can pass `int64`. Zero rows changed means `limit_exceeded`. An amount above the whole daily limit declines without the update. A cap of 0 declines every purchase; it does not mean unlimited. Both sources count into one counter. A limit lowered below current usage needs no special code: every later reserve declines.
- **The counter is restored if the funds check fails after it.** The daily counter is raised before the wallet is looked at, so a funds decline lowers it again in the same transaction. A decline never leaves the counter raised. A card payment skips the funds step (the issuer decides) and never calls the balance reader.
- **Funds are read after the open reservations.** Available is the wallet balance minus open wallet reservations, summed from the reservation rows (a balance column would be a second source of truth). The service reads the open total first and the balance second. A commit that lands between the two reads (the money has moved, then the reservation commits) can then only make the agent look poorer, never richer. The other order could count the same money as spendable twice.
- **A decline is recorded and replays unchanged.** A rule decline writes a `purchases` row with status `declined`, the reason, and `raw = {"decline": {reason, rule, subject, values}}`, and commits. The owner can read the rule and the numbers later, and the same request ID returns the same answer even if the agent was unfrozen in between. Values are `int64` micros, never floats. The rules are `frozen`, `expired`, `allowed_sellers`, `blocked_category`, `per_purchase_cap`, `daily_limit` and `funds`; `subject` holds the host, the category or the RFC 3339 expiry.
- **One request ID, one purchase.** The first lookup after the lock is by `(agent, request ID)`. A hit is returned as it is, flagged as replayed, with no rule check and no change to the counter. Twenty concurrent identical calls make one purchase, because the lock lets the first finish before the second looks.
- **A balance-read failure is an error, not a decline.** If the reader fails or times out (`BalanceTimeout`, 5 seconds by default), everything rolls back, no row is written, and the caller gets `ErrBalanceUnavailable` wrapping the cause, which the pay flow maps to `processor_unavailable`. A later call with the same request ID is then a fresh attempt.
- **Commit and release are keyed by purchase and safe to repeat.** `Commit` flips a reserved reservation to committed with one statement and leaves the counter alone. `Release` flips it to released and lowers the counter for the reservation's own `usage_date`, in one transaction. Either one on a reservation that is no longer open changes nothing and returns the current status, so a commit after a release (or the reverse) is a no-op. Neither takes the agent lock, and neither updates `purchases.status`: the pay flow owns purchase transitions. There is no lock-order cycle with `Reserve` (agent, then the day's counter row; release: reservation, then the counter row).
- **The UTC day comes from `clock`.** The day is the UTC date of `clock.Now()` whatever zone the clock reports.
- **Seller and category matching.** The host is lower-cased and compared with `allowed_sellers.host` (no port, ADR 0014). The category is compared lower-cased with `blocked_categories`, only when one is given. In this release the category input is always empty: seller descriptors arrive with epic A3.
- **`internal/reasons` holds the eleven reasons and which of them may be retried** (`seller_error`, `payment_expired`, `processor_unavailable`). The tables that map card codes, HTTP replies and chain errors onto them stay with the pay flow (ADR 0017).
- **Property tests.** `pgregory.net/rapid` v1.3.0 (pinned in ADR 0012, source and API read from the module 2026-12-05, https://pkg.go.dev/pgregory.net/rapid) drives two properties from eight goroutines: the daily counter equals the committed plus reserved total and never passes the daily limit or the cap (P1), and open wallet reservations never pass the balance (P2). rapid's `T` is not goroutine-safe, so each iteration draws the whole list of operations first and the goroutines only run it. The harness debits the fake balance before it commits a wallet reservation, as real money would move first.

## Considered Options

- **Record rule declines (chosen)** against **leave them unrecorded.** Unrecorded declines leave nothing to explain later and a retried request would be checked again and might answer differently.
- **Check funds before taking the lock.** Rejected: the balance would be stale by the time the reservation is written.
- **A balance column on the agent instead of summing reservations.** Rejected: a second source of truth that can drift from the reservations.
- **A savepoint instead of `LowerUsage` after a funds decline.** Equal in effect. The explicit lowering is smaller code, so it was chosen.
- **Treat a balance-read failure as a decline.** Rejected: an RPC outage is not the agent's fault and must be retryable, and a recorded decline would replay forever.

## Consequences

- The wallet balance cache (A1.6, 5 seconds) can overstate funds right after a commit, because the reservation stops counting while the cached balance has not dropped yet. A1.6 or A1.7 must invalidate the cache when a reservation is committed. Nothing here builds that.
- The balance read happens while the agent lock and a pool connection are held, for at most `BalanceTimeout`. One agent's payments are serial, which is all the ordering v1 needs, and a slow RPC delays only that agent's other payments.
- An approved reserve and a decline both cost one write transaction; a replay costs the lock and one read.
- `Reserve` does not compare a replayed request with the original: the same request ID with a different amount returns the first result. The pay flow takes the amount from the seller's terms, so it cannot differ for one request ID unless the seller changes its price; that case belongs to the pay flow.
