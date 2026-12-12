# Allowance

A spending gateway for AI agents. An owner gives each agent rules and a wallet, and can connect a card issuer so the agent can also pay card checkouts.

## Language

**Issuer**:
The company that issues the cards, for example Drizzle and Pour. It holds the money behind a card.
_Avoid_: Bank, card provider

**Connection (to an issuer)**:
The owner's link between their gateway account and one issuer, made with the key pair the issuer gave them. It is either working or broken.
_Avoid_: Integration, link

**Issuer account**:
The owner's account at the issuer. Its main balance is the money the owner can still hand out to agents.
_Avoid_: Wallet, main wallet

**Onboarding**:
Giving an agent a card at the issuer: it gets its own sub-account, an allocation of money and a card.
_Avoid_: Provisioning, enrolment

**Sub-account**:
The issuer's sub-wallet under an owner's issuer account, with its own card and limits. An Allowance agent may be connected to one; the agent itself belongs to the gateway, not the issuer.
_Avoid_: Issuer agent

**Agent status**:
Whether the issuer treats an agent's sub-account as open, frozen or closed. It can differ from the gateway's own view for a short time.
_Avoid_: Agent state

**Checkout session**:
One shop's open order for one basket of goods, which the agent completes by paying. It ends in at most one order.
_Avoid_: Cart, basket

**Retryable decline**:
A refused card payment that is temporary, so trying again later can succeed. The retry is a new purchase.
_Avoid_: Soft decline, temporary failure

**Task**:
One goal an agent works on, with its own limits on steps, time and cost. An agent has at most one open task; it ends done, stopped by the owner, or at a limit.
_Avoid_: Job, run, session

**Activity**:
The record of every tool call an agent makes, with what went in and what came out, kept for the owner to read. Nothing in it is ever changed or removed.
_Avoid_: Audit log, history

**Step**:
One tool call made by an agent, counted against its task's step limit.
_Avoid_: Turn, action

**Cost cap**:
The most a task may spend on the language model that drives it. It is separate from what the agent may spend on purchases.
_Avoid_: Budget, spend limit

**Withdrawal**:
The owner moving USDC out of an agent's wallet to an address of their choosing. It is the owner's own money, so it is not agent spending.
_Avoid_: Payout, transfer out

**Relayer**:
The party that sends a signed wallet transfer to the chain and pays its gas, so the agent wallet needs no gas of its own.
_Avoid_: Sender, gas wallet

**Hosted mode**:
The setting in which the gateway serves the public demo. No model key is held and no model runs on the server; visitors drive their agents from their own MCP clients; card money is simulated on the hosted Drizzle demo; a faucet funds each new agent; sign-up and agent calls are rate limited.
_Avoid_: Cloud mode, demo mode

**Visitor**:
A person who uses the hosted gateway with their own owner account, their own Drizzle demo account and their own MCP client. Nothing is shared between visitors.
_Avoid_: Guest, demo user

**Faucet**:
The capped pool of testnet USDC that the hosted gateway draws on to fund each new agent. It is off outside hosted mode.
_Avoid_: Airdrop, drip

**Grant**:
One fixed amount of testnet USDC that the faucet sends to one new agent's wallet. It is recorded as pending, sent, confirmed or failed, and each agent gets at most one.
_Avoid_: Top-up, bonus

**Trusted proxy**:
A reverse proxy the operator names in configuration, whose `X-Forwarded-For` header the gateway believes. For any other peer the header is ignored and the connecting address counts.
_Avoid_: Load balancer, ingress

**Owner**:
The person who signs up to the gateway, creates agents, sets their rules and moves money to their cards. Each owner sees only their own agents, purchases and connections.
_Avoid_: User, customer, account holder

**Agent**:
An MCP client the owner has registered. It holds an `alw_` key, one USDC wallet and, if connected, one card. It can spend only through the gateway.
_Avoid_: Bot, assistant, worker

**Wallet**:
The USDC address an agent pays x402 sellers from. It needs no gas.
_Avoid_: Account, balance

**Custody**:
Who holds a wallet's key: the gateway, the owner or a custody provider. A gateway-held wallet can pay unattended. An owner-held wallet pays only through a confirmation, because the owner signs each payment.
_Avoid_: Wallet type, self-custody (say owner-held), custodial (say provider-held)

**Custody provider**:
A company that holds a wallet's key and signs a payment when the gateway asks.
_Avoid_: Custodian, payment provider (that is the card side)

**Event**:
A message the gateway sends to the owner's app when a purchase starts waiting for a confirmation or reaches its end.
_Avoid_: Notification, webhook (that is how an event is delivered)

**Seller**:
A merchant that sells over x402: it answers `402 Payment Required` with a price and a payee, and takes a signed payment on the second request.
_Avoid_: Merchant (for x402 only), vendor

**Seller descriptor**:
What a seller says about itself at `GET /v1/merchant`: its category, its payee and whether it delivers to a buyer-chosen address. The gateway reads it before the first call to a host and keeps it for an hour.
_Avoid_: Manifest, profile

**Purchase**:
One payment attempt for one request ID, from an agent to a seller or a shop. It ends approved, declined, expired, paid without delivery or refunded. A declined purchase is kept with the rule that declined it.
_Avoid_: Order, transaction

**Reservation**:
The amount a purchase holds against an agent's limits while it is in flight. It is committed when the purchase is approved and released when it is declined, expires or is refunded.
_Avoid_: Hold (a card hold is the issuer's, not the gateway's)

**Confirmation**:
The owner's yes or no to one purchase that a rule sent to them. The purchase waits, keeping its reservation, until the owner confirms it, rejects it or the wait runs out.
_Avoid_: Approval (approved is how a purchase ends), human in the loop, hold

**Payment provider**:
The party that turns a card into a one-time token for a checkout session, named in the operator's configuration. A card goes only to a provider on that list.
_Avoid_: Acquirer (the gateway does not call the acquirer directly)

**Idempotency key**:
A label a client sends with a mutating request. The same key with the same body returns the first reply and has one effect; the same key with a different body is refused.
_Avoid_: Request ID (the MCP payment tools call their key a `request_id`)

**Reconciler**:
The background loop, every 30 seconds, that finishes or expires purchases, withdrawals and faucet grants left half-done. It never resends a payment.
_Avoid_: Cron, janitor
