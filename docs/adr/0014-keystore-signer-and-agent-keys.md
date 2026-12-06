---
status: accepted
---

# Wallet keys, agent keys and sealed replies

Picked by Claude on Denton's delegation, 2026-12-05.

Every agent gets its own wallet key and its own bearer key. Both are secrets the gateway must hold or check without ever showing them again, and the idempotency table (ADR 0024) stores replies, which for two routes now contain a secret.

## Decision

- **A software keystore behind two small interfaces.** `wallet.Keystore` has `Seal(plaintext, aad)` and `Open(sealed, aad)`. `wallet.Signer` has `SignHash(ctx, ref, digest)`. The software versions are AES-256-GCM with a fresh random 12-byte nonce per seal (stored as nonce then ciphertext), and a signer that loads the sealed key by reference, opens it, signs and clears the byte copy again. Nothing is cached. An HSM or a smart account can replace either one without touching callers. The signer takes a 32-byte digest, not typed data: the EIP-712 hashing belongs to the wallet code that A1.6 adds, and a hardware module signs digests too.
- **`ALLOWANCE_MASTER_KEY`** is required (32 bytes or more, no default in code, redacted like the JWT key). Each use gets its own AES key through stdlib `crypto/hkdf` (SHA-256) with the purpose as the info string: `wallet keys` and `idempotency replies`. A value sealed for one purpose does not open for the other. The additional data binds a wallet key to `wallet_keys:<ref>` and a stored reply to its owner and idempotency key, so a ciphertext copied to another row fails to open. Losing the master key makes every wallet key unreadable; there is no rotation of it yet.
- **Wallet keys.** `go-ethereum` v1.17.11, `crypto` package only (`GenerateKey`, `FromECDSA`, `ToECDSA`, `PubkeyToAddress`, `Sign`), for secp256k1 and the EIP-55 address. `CGO_ENABLED=0 go build ./...` works: the library falls back to a pure-Go curve. The private key is sealed into `wallet_keys.key_enc`, `agents.wallet_key_ref` holds `wallet_keys.ref` (a random UUID), and the raw byte copy is cleared after sealing. Go does not guarantee that the `big.Int` inside `*ecdsa.PrivateKey` is wiped, so memory hygiene is best effort. The key is never logged and never returned.
- **Agent keys.** `alw_` plus 32 bytes from `crypto/rand` as 43 base62 digits (62^43 exceeds 2^256, so it always fits; zero padded to a fixed width). Stored as SHA-256 in `agents.key_hash` (unique) with the first 8 characters in `key_prefix`. SHA-256 and not a slow hash because the key is 256 bits of randomness, so there is nothing to guess. `agents.Authenticate` refuses any string that is not exactly the right shape before it hashes, then looks the hash up. A closed agent's key stops working; frozen and expired agents still authenticate, so their payments can decline with a reason they can read. Rotation replaces the hash in the same statement that stores it, so the old key fails at once. The key is shown in the create and rotate replies only.
- **Stored replies are sealed.** The idempotency middleware seals every 2xx reply it stores with the `idempotency replies` keystore, and a replay opens it. So a replay of create or rotate returns the same key to the same owner for the same idempotency key, and no plaintext `alw_` key is ever in the database. Sealing every reply, not only these two, means a later route that returns a secret cannot forget. This replaces the "plain bytes" consequence of ADR 0024.
- **Agents.** `POST /v1/agents` writes the agent, its wallet key, its rules and its allowed sellers in the request transaction. `PATCH` merges rule fields, replaces `allowed_sellers` as a whole list, and freezes or unfreezes; `rules.version` rises only when a rule value actually changes. `DELETE` sets the status to `closed` and keeps every row, including the wallet key, because funds can still sit at the address. A closed agent cannot be changed or rotated (409 `agent_closed`), and closing twice changes nothing. `PATCH`, `DELETE` and key rotation lock the agent row first (`for update`), the same lock that serializes an agent's payments later. Amounts in rules are decimal strings parsed by `internal/money` (up to 6 decimals, no signs or exponents, `int64` micros).
- **A seller is a host name, without a port.** `allowed_sellers.host` is a lower-case DNS name: no scheme, port, path, user, brackets or IP literal (a host whose last label is a decimal or `0x` number is refused, because URL parsers read it as an IPv4 address), at most 253 characters, punycode for international names. Sellers are matched on `URL.Hostname()`, so every port of a host is the same seller. A1.5 and A1.7 must compare the same way. At most 100 allowed sellers and 100 blocked categories per agent.

Docs read 2026-12-05: https://pkg.go.dev/github.com/ethereum/go-ethereum@v1.17.11/crypto and https://pkg.go.dev/crypto/hkdf.

## Considered Options

- **AES-256-GCM under a key derived from one master key (chosen).** Standard library only, small, and the interface lets an HSM replace it.
- **Envelope encryption with a key per agent.** Rejected for v1: more moving parts and no gain while one master key protects them all.
- **A cloud key service.** Rejected: an account, a network call per payment and a cost, for a portfolio project.
- **Store replies in plain text and redact the key.** Rejected: the replay must return the same key, so the key would have to be stored somewhere.
- **Seal only the replies of routes that return a secret.** Rejected: a forgotten route would leak.
- **A slow hash (argon2id) for agent keys.** Rejected: the key is random, and a slow hash would make every MCP call expensive.
- **Match sellers on host and port.** Rejected: ports differ between local and real deployments for no reason an owner cares about.

## Consequences

- The master key must be set wherever the gateway runs (Compose has a local-only default). Changing it makes stored wallet keys and stored replies unreadable.
- A replay of a create or rotate call returns the plaintext key again, to the owner who holds the idempotency key and the session token. It is not a way to read a key later without that key. Stored replies are never swept, so there is no time bound on a replay: anyone who holds a stolen owner token and knows the idempotency key and the exact body can get a live agent key back without rotating it. Follow-up: a retention window (for example 24 hours) for key-bearing replies, with a sweep. A1.9 owns it, as its hardening step before `make demo` is shown to anyone.
- The agent list and read replies show `key_prefix` only.
- Agent replies carry no balances yet: the wallet balance arrives in A1.6 and the card balance with an issuer, in epic A4.
- Dependencies: `github.com/ethereum/go-ethereum` v1.17.11 is now a direct dependency. It raised some indirect modules (OpenTelemetry v1.46.0, testify, logr) through its own requirements; the Go version is unchanged. It also added the indirect modules `decred/dcrd/dcrec/secp256k1/v4`, `holiman/uint256` and the zkVM runtime modules `ProjectZKM/Ziren/.../zkvm_runtime` and `0xPolygonHermez/zisk/ziskasm/lang/go`, and swapped `gopkg.in/yaml.v3` for `go.yaml.in/yaml/v3` v3.0.5.
