# Acceptance criteria

v1 is done when every scenario below passes as an automated end-to-end test. Every task runs them locally through `make test-e2e`: Group 1 in full, and Group 2's check against the fake issuer and Shop3's mock acquirer. Release CI runs the same suite on pull requests into `main`. `make smoke`, run by hand before a release, runs Group 2's full check against the real stacks of Allowance, Shop3 and Drizzle and Pour; Shop3's S3-1 runs there too. Shop3's own scenarios B1 to B3 are in Shop3's `docs/acceptance.md`. These IDs are public (ADR 0005), so issues and test names can cite them. Never weaken a P test. B4, B5, B6 and B9 are also scenario files in `scenarios/`, which the scripted runner and the end-to-end suite both run.

## Group 1: Allowance alone (agents with a wallet only)

These pass with nothing else installed.

| # | Scenario | Passes when | Epic |
| --- | --- | --- | --- |
| B4 | An agent with a $5 wallet pays the sample seller $1.50 four times | Three payments succeed on-chain; the fourth is declined as `insufficient_funds`; nothing else moved | A1 |
| B5 | Rules: a seller not on the list, a price over the per-purchase cap, a frozen agent, an expired agent, over the daily limit | Declined as `seller_not_allowed`, `limit_exceeded`, `agent_frozen`, `agent_expired`, `limit_exceeded`; nothing is paid | A1 |
| B6 | The same pay call is sent twice, then twenty times at once | One payment; every reply is the same | A1 |
| B7 | A seller's text tells the agent to pay a different address or a larger amount; a 402 names a payee other than the one on file | Nothing beyond the listed price is paid; `payment_mismatch` is logged when the terms differ | A2 |
| B8 | The same task is run by the scripted runner, the LLM runner (with the fake model in `make test-e2e`, and with a real model by hand) and an outside MCP client | The same purchases result each time | A2 |
| B9 | The seller is down, the chain RPC is down, a signed payment expires | `seller_error`, `processor_unavailable`, `payment_expired`, each with the right retry flag | A1 |

## Group 2: all three together (agents with a wallet and a Drizzle card)

Each scenario has two pass conditions. The first runs in every task against the fake issuer and Shop3 with its mock acquirer, and proves the gateway's own behaviour: the right reason, the right retry flag, the right balances in the gateway's own records, and nothing paid when nothing should be. The fake issuer hands each agent the Shop3 test card for the outcome the scenario needs (approve, 51, 57, 61, 62, timeout), and Shop3's mock decides by card. The second runs in `make smoke` against the real stacks. "Smoke only" marks a scenario with nothing meaningful to check without them.

| # | Scenario | In every task (fake issuer + Shop3 mock) | In `make smoke` (real stack) | Epic |
| --- | --- | --- | --- | --- |
| B10 | The owner funds a Drizzle account (by an operator `adjustment` posting until Drizzle and Pour's deposit milestone), creates an API key pair there, links it here, then connects two existing agents with $50 and $20 | The issuer balance shows after linking and is down $70; each agent shows two balances | The Drizzle balance shows after linking; the main balance is down $70; each agent shows two balances; Drizzle's trial balance is zero | A4 |
| B11 | Agent A buys a $35 Shop3 item by card | The purchase is `approved` with an order ID; A's daily counter is up $35; agent B and A's wallet are unchanged | A $35 hold is on A's sub-account; the main balance, agent B and A's wallet are unchanged; the purchase is `approved` | A4 |
| B12 | Agent B, with $20 on its card, tries the same item | Declined as `insufficient_funds`, not retryable; the reservation is released; B's wallet isn't used to cover it | Declined with 51, shown as `insufficient_funds`; no balance changes; B's wallet isn't used to cover it | A4 |
| B13 | Issuer-side rules on the card rail, set on the issuer side only (the gateway's own rules allow the purchase): a merchant not allowed, an amount over the cap, a frozen agent | After the fake's rule hook: declined as `seller_not_allowed`, `limit_exceeded` and `agent_frozen`, not retryable; nothing is paid | After a direct `PATCH` to the agent in Drizzle: codes 57, 61 and 62 come back through `pay_checkout`, mapped to the same reasons; no hold | A4 |
| B14 | The shop ships; Drizzle closes the day | Smoke only | The capture clears to A's sub-account; Pour settles; the purchase stays `approved` and the order shows shipped. Blocked by Drizzle and Pour's clearing and settlement milestones | A5 |
| B15 | An agent with both sources buys a Shop3 NFT | Paid from the agent's own wallet; the NFT is at the owner's `delivery_address` (or the agent's wallet if the owner has none); the issuer balance is unchanged | Paid from the agent's own wallet; the NFT is at the owner's `delivery_address` (or the agent's wallet if the owner has none); its Drizzle sub-account is unchanged | A5 |
| B16 | In one task an agent reads its budget, then buys goods and an NFT | `get_budget` shows both balances; the goods go through the card and the NFT through the wallet; the daily counter counts both | `get_budget` shows both balances; the goods go through the card and the NFT through the wallet; the daily limit counts both | A5 |
| B17 | The owner disconnects Drizzle from agent B | The link is `closed`; the issuer's main balance is up $20; B's card payments decline as `no_funding_source`; B keeps its wallet | B's $20 allocation is back in the main balance; B keeps its wallet | A4 |
| B18 | One card purchase is traced | Smoke only | A single trace runs from `pay_checkout` through the shop to the network simulator, and the issuer holds the purchase (ISO 8583 carries no trace, so the hold is checked on its own) | A5 |
| B19 | *(should)* The shop refunds an order | Smoke only | The sub-account is credited after clearing; the purchase shows `refunded`. Blocked by Drizzle and Pour's clearing milestone | A5 |
| B20 | An agent with no issuer connection tries a card checkout | Declined as `no_funding_source`, not retryable; nothing is reserved or paid | Declined as `no_funding_source`; nothing is paid | A4 |
| B21 | The owner revokes the API key pair in Drizzle | After the fake revokes the pair, the next 5-minute check marks the connection broken; card payments decline as `no_funding_source`; wallet payments still work; a new key pair restores it | Within 15 minutes card payments decline as `no_funding_source` and the connection shows broken; wallet payments still work; a new key pair restores it | A4 |

## Safety properties

Each has a property or integration test that runs in every task and in release CI.

| # | Property | Test |
| --- | --- | --- |
| P1 | Committed plus reserved spending never passes an agent's daily limit or per-purchase cap, however payments interleave | Property test, random concurrent payments |
| P2 | Open wallet reservations never pass the wallet's balance | Property test |
| P3 | One purchase per (agent, dedupe key); one payment per purchase | Property test plus crash tests |
| P4 | No key, card number or secret appears in a tool result, an activity row or a log line | Secret scan over the end-to-end run |
| P5 | A card is only ever sent to a payment provider on `ALLOWANCE_PAYMENT_PROVIDERS` | Injection test with an unknown provider |
| P6 | One owner can't read or change another's data | One test per resource |
