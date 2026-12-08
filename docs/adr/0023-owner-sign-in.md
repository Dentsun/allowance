---
status: accepted
---

# Owner sign-in: argon2id and HS256 tokens

Picked by Claude on Denton's delegation, 2026-12-05.

## Decision

- **Passwords** are hashed with argon2id from `golang.org/x/crypto` v0.55.0 (`argon2`, moved from indirect to direct): memory 19456 KiB, time 2, one thread, a 16-byte random salt, a 32-byte key. They are stored as a PHC string, `$argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>` (raw standard base64). Verification reads the parameters from the stored string, so they can be raised later, and refuses anything that is not argon2id v19 or whose parameters exceed 262144 KiB, time 10 or 4 threads, so a corrupt row cannot ask for gigabytes. Comparison is constant time.
- **At most four hashes run at once**, process wide, shared by hashing and verifying (a buffered channel). A waiting request gives up when its context ends. Four hashes of 19 MiB is about 76 MiB, so the Compose `mem_limit` of the gateway goes from 128m to 256m.
- **Tokens** are HS256 JWTs from `github.com/golang-jwt/jwt/v5` v5.4.0 with `iss` `allowance`, `sub` the owner ID, `iat` and `exp` (15 minutes). The parser allows only HS256, requires `exp`, checks the issuer and reads time from `internal/clock`, so tests move a fake clock. A token is rejected at exactly its `exp`. The key is `ALLOWANCE_JWT_KEY`: required, at least 32 bytes, no default in code; `config.Load` names the variable in its error and never prints the value, and `Config` redacts it in `String`, `%#v` and `slog`. Compose has a local-only default and `env.example` a placeholder.
- **Login failures look alike.** An unknown email, a wrong password and an email or password that fails the format rules all answer 401 `invalid_credentials` with one body. For an unknown email the gateway still runs one verification against a fixed dummy hash, computed at start, so the two cases cost about the same.
- **Emails** are trimmed, lowercased, ASCII only (so Go and Postgres can never disagree about lowercasing), 3 to 254 bytes, and must parse as a bare address with `net/mail`. The table also enforces lowercase.
- **Passwords** must have at least 8 characters and at most 256 bytes (the cap bounds hashing work).
- The token is returned once by login and is never logged or stored.

Docs read 2026-12-05 (with `go doc`): https://pkg.go.dev/golang.org/x/crypto/argon2 and https://pkg.go.dev/github.com/golang-jwt/jwt/v5.

## Considered Options

- **argon2id with OWASP's minimum cost, PHC string (chosen).** Memory-hard, parameters travel with the hash.
- **bcrypt.** Rejected: 72-byte input limit and no memory hardness.
- **Larger argon2id memory.** Rejected for now: each hash holds that memory, and the demo runs on a small container.
- **Long-lived tokens, or a refresh flow.** Rejected: more state for a demo; 15 minutes limits the damage of a leaked token.
- **RS256 or EdDSA.** Rejected: one service signs and checks its own tokens, so a shared secret is enough.

## Consequences

- Sign-up reveals that an email is taken (409 `email_taken`).
- There is no login rate limit yet.
- There is no refresh and no revocation: a token works until it expires, and a deleted owner is caught only because `GET` and `PATCH /v1/owners/me` look the row up.
- The delivery address is checked for shape (`0x` and 40 hex digits, not zero) but not for its EIP-55 checksum; that arrives with the wallet task. Update, sprint 6 (A8.7): a mixed-case address must now match its checksum, and an all-lowercase or all-uppercase one is accepted and stored checksummed. Rows saved before that stay lowercase.
- Rotating `ALLOWANCE_JWT_KEY` signs everyone out and, because the idempotency fingerprint derives from it (ADR 0024), makes old keys conflict instead of replay.
