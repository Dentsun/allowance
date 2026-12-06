---
status: accepted
---

# Idempotency keys

Picked by Claude on Denton's delegation, 2026-12-05.

## Decision

- **Every mutating REST call needs an `Idempotency-Key` header** (POST, PUT, PATCH, DELETE under `/v1`): 1 to 255 bytes, each byte printable ASCII (0x21 to 0x7E). Otherwise 400 `invalid_request`, before any database work. The one exception is `POST /v1/sessions`: login changes nothing, and a stored reply would hold a token, so it accepts the header and ignores it.
- **A key belongs to one owner.** The scope is the caller's owner ID, or the all-zero UUID for sign-up, which has no owner yet (so `idempotency.owner_id` has no foreign key). Two owners can use the same key string, but every sign-up key shares the all-zero scope, so strangers who reuse a key string with different bodies collide with 409; clients should send a random key such as a UUID.
- **The key, the change and the reply commit together.** The middleware opens a transaction and claims the key with `insert ... on conflict (owner_id, key) do nothing`. If another open transaction holds the same key, that insert waits. When the other transaction commits, the insert affects no row and a read in the same transaction sees the stored reply; when it rolls back, the insert succeeds and this request does the work itself. So a concurrent duplicate waits for the first with no advisory lock and no polling. When the claim succeeds, the handler runs with that transaction in the request context and writes through it. On a 2xx reply the middleware stores the status and body in the same transaction and commits; only then is the reply sent. A commit error answers 500 and nothing else. Any other status rolls back and is sent as it is, so a failed request is not stored and the same key can be tried again.
- **One connection per request.** While the transaction is open, a handler runs every query on it and never touches the pool. A second connection per request would deadlock once N requests each hold one and wait for another. The four concurrent tests run on a pool of two connections to catch this. The owner-scope check uses the pool, but it finishes before the transaction begins.
- **Same key, different request is 409 `idempotency_conflict`.** A request is the same when its method, path, query string and body bytes are the same: bytes, not parsed JSON. The fingerprint is HMAC-SHA256 under a key derived from the JWT key. It is keyed because the sign-up body holds the password, and a plain SHA-256 stored next to the argon2id hash would be a fast offline guess target. Comparison uses `hmac.Equal`.
- A replay returns the stored status and the stored bytes, so it is byte-identical to the first reply. `idempotency.route` stores `METHOD pattern` for diagnosis.

## Considered Options

- **Claim by insert inside the request transaction (chosen).** One mechanism covers the sequential and the concurrent duplicate, and the key can never be stored without its change.
- **A separate transaction to claim, then another for the work.** Rejected: a crash between them leaves a claimed key with no change, and a second connection per request.
- **An advisory lock per key.** Rejected: the insert already waits for exactly the right moment.
- **Plain SHA-256 of the request.** Rejected for the password reason above.
- **Store replies for every status.** Rejected: a validation error or a transient 500 would be replayed forever.

## Consequences

- Rows are kept with no sweep yet. Stored replies are now swept after 24 hours (ADR 0026).
- A stored reply is the reply body in plain bytes. The sign-up and profile replies hold no secret; a later route that returns a secret once must decide how its stored reply is protected. ADR 0014 settles it: every stored reply is now sealed.
- Rotating the JWT key changes the fingerprint key, so a key used before the rotation conflicts instead of replaying.
- A request that waits on a key held by a slow first request waits as long as that request runs.
- Sign-up hashes its password inside the open transaction, so a burst of sign-ups larger than the pool holds every connection until the hashes drain. There is no rate limit yet.
- A replay sends only `Content-Type`. A later route that sets another header (such as `Location`) on its 2xx reply must store its headers.
