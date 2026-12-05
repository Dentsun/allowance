# Rules for coding agents

These rules apply to every change, by a person or an agent.

1. The design spec is kept outside this repository (ADR 0002). The rules below, the ADRs and the component READMEs are its public record: if the code must differ from them, update them in the same pull request and say why.
2. Regression rule: when you hit a bug, first write a test that fails because of it, then fix it, then keep the test. The pull request names that test.
3. Never weaken, skip or delete a safety test (spending limits, one payment per request, secrets never reaching the model, tool-injection tests) to make a change pass.
4. One build task per pull request. A task is done when its tests pass, lint and tests are green, and the component README is current.
5. Every new mutating endpoint and every pay tool ships with a duplicate-request test and a concurrent-request test.
6. No new dependency or container without an ADR in `docs/adr/`.

## Safety properties

Each holds at all times and has a test.

- An agent can never spend past its per-purchase cap or its daily limit, however its payments interleave.
- One payment request pays at most once, however often it is retried.
- No tool takes an amount, a payee, a card number or an address from the model. Those always come from the seller's own record or the owner's rules.
- Keys, card numbers and secrets are never logged, never returned after creation and never placed in a tool result.
- A card is sent only to a payment provider on the gateway's own configured list.

## Boundaries

- Money is `int64` micros (1 USD is 1,000,000 micros). No floats. Amounts in JSON are decimal strings with a currency.
- One owner's data is never readable or changeable by another owner. Every query filters on the owner.
- Outside effects follow intent before effect: record what is about to happen, then act, with a key the other side can dedupe on.
