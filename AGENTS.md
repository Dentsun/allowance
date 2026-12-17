# Rules for coding agents

These rules apply to every change, by a person or an agent.

1. The design spec is kept outside this repository (ADR 0002). The rules below, the ADRs and the component READMEs are its public record: if the code must differ from them, update them in the same pull request and say why.
2. Regression rule: when you hit a bug, first write a test that fails because of it, then fix it, then keep the test. The pull request names that test.
3. Never weaken, skip or delete a safety test (spending limits, one payment per request, secrets never reaching the model, tool-injection tests) to make a change pass.
4. One build task per pull request. A task is done when `make lint`, `make test` and the integration tests it touched pass locally and the component README is current; the full `make test-int` and `make test-e2e` run once at the end of a stream (ADR 0039). CI runs the fast job (`check-gen`, `lint`, `test`) on pull requests into `dev` and `main`, and the Docker jobs only on release pull requests into `main` or by hand (ADR 0066), so the local run is the check.
5. Every new mutating endpoint and every pay tool ships with a duplicate-request test and a concurrent-request test.
6. No new dependency or container without an ADR in `docs/adr/`.
7. Before writing a helper, test harness or fake, search the repo for one. A second copy goes into a shared package with the differences as parameters; never copy another package's helper.

## Safety properties

Each holds at all times and has a test. [`docs/acceptance.md`](docs/acceptance.md) lists them with their `P` IDs, beside the acceptance scenarios (ADR 0005).

- An agent can never spend past its per-purchase cap or its daily limit, however its payments interleave.
- One payment request pays at most once, however often it is retried.
- No tool takes an amount, a payee, a card number or an address from the model. Those always come from the seller's own record or the owner's rules.
- Keys, card numbers and secrets are never logged, never returned after creation and never placed in a tool result.
- A card is sent only to a payment provider on the gateway's own configured list.
- A purchase that needs its owner's confirmation is never signed or paid without one: the flow parks before signing, and the statement that moves a purchase to paying refuses one with no confirmation (P7).
- A frozen, closed or expired agent never starts a payment: the flow checks the agent before it signs, sends the owner's profile or asks for a card token, and the statement that moves a purchase to paying refuses one whose agent is not active and unexpired (P8).
- A payment from an owner-held wallet is sent only with the owner's signature over exactly the reserved amount, the payee and the purchase's one-time number; the gateway checks it before the purchase leaves waiting and never signs for such a wallet (P9).

## Boundaries

- Money is `int64` micros (1 USD is 1,000,000 micros). No floats. Amounts in JSON are decimal strings with a currency.
- One owner's data is never readable or changeable by another owner. Every query filters on the owner.
- Outside effects follow intent before effect: record what is about to happen, then act, with a key the other side can dedupe on.
- Outside local mode, a URL from the agent or an owner (a seller or shop host the operator did not list, a webhook) goes through the connect-time address check in `internal/netguard`; a URL from the operator's configuration does not (ADRs 0091 and 0098).
