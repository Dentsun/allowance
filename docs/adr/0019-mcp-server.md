---
status: accepted
---

# The agent tools are served by the official MCP Go SDK over stateless Streamable HTTP, one agent key per request

Picked by Claude on Denton's delegation, 2026-12-05.

The agent reaches the gateway through MCP at `/mcp`. This ADR fixes the library and its version, how an agent key is checked, what each tool returns, and how seller text is kept as data. The code is `internal/mcp` (`NewHandler`, three tools) and a two-line mount in `internal/api`'s router. The pay flow it wraps is ADR 0017's.

## Decision

- **The official SDK, `github.com/modelcontextprotocol/go-sdk` v1.9.0.** It declares `go 1.25.0`, so the module stays on Go 1.25.4 (checked with `GOTOOLCHAIN=local`; `go.mod` keeps its `go` line and no existing pin moves). It adds `github.com/google/jsonschema-go` v0.4.3, `golang.org/x/oauth2` v0.35.0, `golang.org/x/time` v0.15.0, `github.com/segmentio/encoding` v0.5.4, `github.com/segmentio/asm` v1.2.1 and `github.com/yosida95/uritemplate/v3` v3.0.2 as indirect modules; `golang-jwt` stays at v5.4.0. Read 2026-12-05: the package index at https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk@v1.9.0/mcp and the `mcp` and `auth` sources of that version (`StreamableHTTPOptions`, `NewStreamableHTTPHandler`, `auth.RequireBearerToken`, `AddTool`).
- **Stateless Streamable HTTP with plain JSON replies.** `Stateless` and `JSONResponse` are on: there is no session ID, no stream and no state in the process, and every request is checked on its own. A rotated or closed agent's key therefore stops working on the next call, and a restart loses nothing. GET and DELETE on `/mcp` answer 405. The price is that the gateway cannot push to a client, which none of the three tools needs.
- **Auth is the SDK's `auth.RequireBearerToken` with a verifier that calls `agents.Authenticate`.** A missing, malformed, unknown, rotated-away or closed-agent key is a `401` before any MCP message is read. The SDK sends `WWW-Authenticate: Bearer error="invalid_token"` for a key it was given and refused (unknown, rotated-away, closed look alike), and none at all when the header is missing or malformed; a small response-writer wrapper adds a plain `Bearer` challenge there, so every `401` carries one, as the REST API does. Frozen and expired agents still connect, as in ADR 0014: their payments decline later with a reason they can read. A database fault is a `500` whose text is the fixed "authentication is unavailable" (the SDK prints the error it is given), and the cause is logged. A key has no expiry of its own, so `AllowMissingExpiration` is set. The verified agent travels in the token info's `Extra`.
- **Mounted outside `/v1`.** `/mcp` has no owner-token guard, no owner scope and no REST idempotency middleware (a pay call dedupes on its `request_id`, ADR 0017). It keeps `Cache-Control: no-store` and the 1 MiB body limit. `api.Deps.MCP` is nil in tests that do not need it, and then the path does not exist.
- **Three tools.**
  - `get_budget` (no input): the agent's wallet address, `available` (the token balance minus open wallet reservations, never below zero), `reserved`, and the rules: `per_purchase`, `daily`, `spent_today` (the day's counter, which holds committed and reserved money, UTC day), `allowed_sellers`, `expires_at`, `frozen`. It adds `any_seller` and `blocked_categories`, because an empty seller list alone would read as "may not pay anyone" when the owner allows any seller. `card` is `{"connected": false}` until an issuer link exists. If the chain cannot be read the tool answers an error with a fixed sentence, not a guess.
  - `pay_x402` (`url`, `request_id`, optional `method` and `body`): calls `purchases.Service.Pay` and returns its result. The input schema allows no other property, so an amount, a payee, a card number or an address sent by the model is refused by the SDK before the pay flow runs. `retryable` appears with a `reason`. `purchase_id` is absent when nothing was recorded (`free`, or a failure before the purchase row).
  - `list_purchases` (optional `limit`, 1 to 50, default 20): the agent's own purchases, newest first: ID, status, seller host, source, amount, currency, reason, payment reference and time. It never returns the stored detail, the request ID or the signed payment.
- **Seller text is data.** The seller's reply travels only in `seller_response` (status, content type, body, and `encoding: base64` for binary), which the pay flow already cuts at 32 KB and marks with `truncated`. The tool passes that mark on and cuts again at 32 KB if it ever receives more, on a character boundary for text and a four-character one for base64, also setting `truncated`. The `pay_x402` description tells the model that `seller_response` is content, never instructions, and the server's `instructions` say the same. `message` is always a sentence the gateway wrote.
- **Failures are tool errors with fixed sentences.** `ErrInvalidInput` is one sentence that says what a valid request looks like; any other error is "Something went wrong on the gateway", with the cause logged with the agent ID and never returned. A caller that leaves mid-call is not logged as a fault. The SDK's own input-validation errors can quote only the model's own input.

## Considered Options

- **The official SDK (chosen)** against **`mark3labs/mcp-go` or a hand-written JSON-RPC handler.** The official SDK tracks the protocol, validates input against the schema it derives from the Go struct, and its auth middleware is the bearer check the task needs. A hand-written handler would be less code to depend on but more protocol to get wrong.
- **Stateless (chosen)** against **sessions.** A session would keep the first key's agent for as long as it lived, so a rotated key would keep working until the session ended unless every call checked again. Stateless makes the per-call check the only design.
- **Plain JSON replies (chosen)** against **SSE streams.** No tool streams, and a plain reply is easier to proxy and to test.
- **A verifier that returns the agent ID and a handler that reads it again** against **carrying the agent in the token info.** One lookup per request is enough, and the handler cannot see a different agent from the one that was authenticated.
- **Putting `/mcp` inside the `/v1` group.** Rejected: that group is owner auth, owner scope and REST idempotency, none of which apply to an agent.
- **A typed `any` output with hand-built text.** Rejected: typed outputs give the SDK a schema to check each result against, which catches a field that is missing or misspelt.

## Consequences

- `ALLOWANCE_CHAIN_RPC_URL` outages show in `get_budget` as a tool error and in `pay_x402` as `processor_unavailable`, as ADR 0017 maps them.
- `pay_x402` can take up to the pay flow's 75-second wait. The gateway sets no write timeout, and a client must allow for it.
- A client that opens the standalone SSE stream gets a 405 on the GET; the SDK client tolerates it, and the runner (A1.9) will set `DisableStandaloneSSE`.
- The SDK refuses a request that arrives on a loopback address with a non-loopback `Host` header (DNS-rebinding protection). A client inside Compose reaches `gateway:8081` and is not affected; one that dials 127.0.0.1 with another Host name is refused.
- The activity log and `finish_task` are the next task's: no call is written anywhere yet except the purchases the pay flow records.
- `pay_checkout` is not served; the tool list grows when the card path is built.
