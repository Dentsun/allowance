---
status: accepted
---

# The pages sign with the browser's wallet through a small script of our own

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Adds to ADRs 0084 and 0020.

## Context

ADR 0084 says the built-in confirmation page has a button that signs with the owner's browser wallet, so an owner-held wallet works with no host app. The pages are plain HTML with htmx (ADR 0020), no build step, and a content security policy that allows scripts only from the gateway itself.

## Considered Options

- **A script of our own that talks to the wallet the browser extension provides (chosen).**
- **A wallet library.** Rejected: a new dependency and a build step for one button. It would add wallets that connect by QR code, which nobody has asked for.
- **No button; the API only.** Rejected: ADR 0084 promises the pages work alone.

## Decision

- One static script, served by the gateway like the others. For a waiting purchase of an owner-held wallet, the panel shows "Sign and confirm" instead of "Confirm".
- On a click the script reads the payment to sign (ADR 0100), asks the browser wallet for its account, checks that the account is the agent's wallet address and the wallet is on the gateway's chain (asking it to switch if not), asks for a typed-data signature, and posts the confirm form with the expiry and the signature.
- With no browser wallet, or the wrong account, the panel says so in a sentence and names the API call that does the same thing. Reject needs no signature and works as before.
- The content security policy is unchanged: the wallet is reached through the page's own script, not through a network call or an inline script.
- The page test injects a stand-in wallet into the browser, whose signature comes from a Go helper in the test stack. No package is added to the page tests.

## Consequences

- Only wallets that a browser extension injects are supported.
- The script is the only client-side code that handles a signature. It never sees a key.
- A wallet library can replace the script later without changing the confirm call.
