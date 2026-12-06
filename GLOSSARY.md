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

**Agent status**:
Whether the issuer treats an agent's sub-account as open, frozen or closed. It can differ from the gateway's own view for a short time.
_Avoid_: Agent state

**Checkout session**:
One shop's open order for one basket of goods, which the agent completes by paying. It ends in at most one order.
_Avoid_: Cart, basket

**Retryable decline**:
A refused card payment that is temporary, so trying again later can succeed. The retry is a new purchase.
_Avoid_: Soft decline, temporary failure
