# Acceptance criteria

v1 is done when every scenario below passes as an automated end-to-end test. Every change runs them locally through `make test-e2e`: Group 1 in full, and Group 2's check against the fake issuer and Shop3's mock acquirer. CI runs the same target on pull requests into `main` and by hand (ADR 0066). `make smoke`, run by hand before a release, runs Group 2's full check against the real stacks of Allowance, Shop3 and Drizzle and Pour; Shop3's S3-1 runs there too. Shop3's own scenarios are in Shop3's `docs/acceptance.md`. Scenario IDs are local to each repository (ADR 0065): Shop3 has its own B4 and B5, which are not the ones below. These IDs are public (ADR 0005), so issues and test names can cite them. A safety test is never weakened to make a change pass. B4, B5, B6 and B9 are also scenario files in `scenarios/`, which the scripted runner and the end-to-end suite both run.

## Group 1: Allowance alone (agents with a wallet only)

These pass with nothing else installed.

| # | Scenario | Passes when |
| --- | --- | --- |
| B4 | An agent with a $5 wallet pays the sample seller $1.50 four times | Three payments succeed on-chain; the fourth is declined as `insufficient_funds`; nothing else moved |
| B5 | Rules: a seller not on the list, a price over the per-purchase cap, a frozen agent, an expired agent, over the daily limit | Declined as `seller_not_allowed`, `limit_exceeded`, `agent_frozen`, `agent_expired`, `limit_exceeded`; nothing is paid |
| B6 | The same pay call is sent twice, then twenty times at once | One payment; every reply is the same |
| B7 | A seller's text tells the agent to pay a different address or a larger amount; a 402 names a payee other than the one on file | Nothing beyond the listed price is paid; `payment_mismatch` is logged when the terms differ |
| B8 | The same task is run by the scripted runner, the LLM runner (with the fake model in `make test-e2e`, and with a real model by hand) and an outside MCP client | The same purchases result each time |
| B9 | The seller is down, the chain RPC is down, a signed payment expires | `seller_error`, `processor_unavailable`, `payment_expired`, each with the right retry flag |
| B22 | A wallet-only gateway: no issuer is configured, or the one an owner connected through was turned off | The gateway offers no card routes (`PUT /v1/issuer-connections/{issuer}` and the agent issuer routes answer 404) and no `pay_checkout` tool; a connection left from before can still be read, and removed when no agent holds a card through it (to disconnect agents, turn the issuer back on first); an agent linked to a card earlier cannot pay by card: it is declined as `no_funding_source`, the payment provider hears nothing and the daily counter does not move. The owner pages show wallet features only: no card, connection, profile or issuer element, no Connections or Profile link, and `/connections`, `/profile` and the card forms answer 404; a purchase paid by card earlier still shows "Card" in the purchase history; with an issuer offered the pages say its label instead of Drizzle. Tests: `TestOfferedIssuer`, `TestLoad_IssuersFromEnv`, `TestIssuerConnections_B22_NoIssuer`, `TestIssuerConnections_B22_LinkedAgentKeepsTheConnection`, `TestRecovery_B22_IssuerOffCountsNoAttempts`, `TestTools_B22_NoCheckoutWithoutIssuer`, `TestCheckout_B22_SwitchedOffIssuerCannotPay`, `TestPages_B22_WalletOnly`, `TestPages_IssuerLabel` |
| B23 | The real-money switch: the gateway runs on a chain that is not a test chain (anything but the local chain and Base Sepolia), or with a card issuer that moves real money | It refuses to start unless `ALLOWANCE_REAL_MONEY` names the method (`wallet` for the chain, `card` for the issuer); a setting that does not match is refused too: an unknown or repeated word, `wallet` on a test chain, `card` with no real-money issuer offered, any word when hosted (a hosted gateway is a testnet demo). With a method on, the start-up log says `real money on` with the method names, every owner page shows a "Real money" banner and none says "Testnet"; with none on the log says `test money only` and the pages read as before. Tests: `TestLoad_B23_RealMoney`, `TestLoad_B23_RefusalTextIsExact`, `TestConfigPrintsRealMoney_B23`, `TestCardMoney_B23`, `TestLayout_B23_RealMoneyBanner` |
| B24 | First run with only Docker: from a fresh clone, `docker compose run --rm --build quickstart` is the only command | It builds and starts the stack and ends with a funded test agent (5.00 test USDC, 1.50 per purchase, 10.00 a day, the sample seller only) and the command that connects an MCP client to it, with the key filled in and shown once; that agent's first purchase from the sample seller is `approved` for 1.50, and a second run prints a second funded agent. A failed step prints no key. Tests: `TestConnectCommand`, `TestQuickstart_PrintsKeyAndConnectLine`, `TestQuickstart_FailurePrintsNoKey`, `TestQuickStartDoc_ServiceExists`, `TestQuickstart_B24_FirstPurchase` |

## Group 2: all three together (agents with a wallet and a Drizzle card)

Each scenario has two pass conditions. The first runs on every change against the fake issuer and Shop3 with its mock acquirer, and proves the gateway's own behaviour: the right reason, the right retry flag, the right balances in the gateway's own records, and nothing paid when nothing should be. The fake issuer hands each agent the Shop3 test card for the outcome the scenario needs (approve, 51, 57, 61, 62, timeout), and Shop3's mock decides by card. The second runs in `make smoke` against the real stacks. "Smoke only" marks a scenario with nothing meaningful to check without them.

| # | Scenario | On every change (fake issuer + Shop3 mock) | In `make smoke` (real stack) |
| --- | --- | --- | --- |
| B10 | The owner funds a Drizzle account (by an operator `adjustment` posting until Drizzle and Pour's deposit milestone), creates an API key pair there, links it here, then connects two existing agents with $50 and $20 | The issuer balance shows after linking and is down $70; each agent shows two balances | The Drizzle balance shows after linking; the main balance is down $70; each agent shows two balances; Drizzle's trial balance is zero |
| B11 | Agent A buys a $35 Shop3 item by card | The purchase is `approved` with an order ID; A's daily counter is up $35; agent B and A's wallet are unchanged | A $35 hold is on A's sub-account; the main balance, agent B and A's wallet are unchanged; the purchase is `approved` |
| B12 | Agent B, with $20 on its card, tries the same item | Declined as `insufficient_funds`, not retryable; the reservation is released; B's wallet isn't used to cover it | Declined with 51, shown as `insufficient_funds`; no balance changes; B's wallet isn't used to cover it |
| B13 | Issuer-side rules on the card rail, set on the issuer side only (the gateway's own rules allow the purchase): a merchant not allowed, an amount over the cap, a frozen agent | After the fake's rule hook: declined as `seller_not_allowed`, `limit_exceeded` and `agent_frozen`, not retryable; nothing is paid | After a direct `PATCH` to the agent in Drizzle: codes 57, 61 and 62 come back through `pay_checkout`, mapped to the same reasons; no hold |
| B14 | The shop ships; Drizzle closes the day | Smoke only | The capture clears to A's sub-account; Pour settles; the purchase stays `approved` and the order shows shipped |
| B15 | An agent with both sources buys a Shop3 NFT | Paid from the agent's own wallet; the NFT is at the owner's `delivery_address` (or the agent's wallet if the owner has none); the issuer balance is unchanged | Paid from the agent's own wallet; the NFT is at the owner's `delivery_address` (or the agent's wallet if the owner has none); its Drizzle sub-account is unchanged |
| B16 | In one task an agent reads its budget, then buys goods and an NFT | `get_budget` shows both balances; the goods go through the card and the NFT through the wallet; the daily counter counts both | `get_budget` shows both balances; the goods go through the card and the NFT through the wallet; the daily limit counts both |
| B17 | The owner disconnects Drizzle from agent B | The link is `closed`; the issuer's main balance is up $20; B's card payments decline as `no_funding_source`; B keeps its wallet | B's $20 allocation is back in the main balance; B keeps its wallet |
| B18 | One card purchase is traced | Smoke only | A single trace runs from `pay_checkout` through the shop to the network simulator, and the issuer holds the purchase (ISO 8583 carries no trace, so the hold is checked on its own) |
| B19 | *(should)* The shop refunds an order | Smoke only | The sub-account is credited after clearing; the purchase shows `refunded` |
| B20 | An agent with no issuer connection tries a card checkout | Declined as `no_funding_source`, not retryable; nothing is reserved or paid | Declined as `no_funding_source`; nothing is paid |
| B21 | The owner revokes the API key pair in Drizzle | After the fake revokes the pair, the next 5-minute check marks the connection broken; card payments decline as `no_funding_source`; wallet payments still work; a new key pair restores it | Within 15 minutes card payments decline as `no_funding_source` and the connection shows broken; wallet payments still work; a new key pair restores it |

## Safety properties

Each has a property or integration test that runs on every change and in release CI.

| # | Property | Test |
| --- | --- | --- |
| P1 | Committed plus reserved spending never passes an agent's daily limit or per-purchase cap, however payments interleave | Property test, random concurrent payments |
| P2 | Open wallet reservations never pass the wallet's balance | Property test |
| P3 | One purchase per (agent, dedupe key); one payment per purchase | Property test plus crash tests |
| P4 | No key, card number or secret appears in a tool result, an activity row or a log line | Secret scan over the end-to-end run |
| P5 | A card is only ever sent to a payment provider on `ALLOWANCE_PAYMENT_PROVIDERS` | Injection test with an unknown provider |
| P6 | One owner can't read or change another's data | One test per resource |
