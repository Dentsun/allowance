---
status: accepted
---

# The issuer connection is checked every five minutes

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

The owner links an issuer such as Drizzle and Pour by giving the gateway an API key pair (a client ID and a secret). A card payment never uses that key: the one-time card token comes from the card network. So if the owner revokes the key at the issuer, nothing in the payment path notices.

A background job checks every issuer connection every five minutes (configurable). It gets a token with the key pair and confirms that the token's scope includes the agent permissions. If the issuer refuses the key pair or the scope lacks the agent permissions, the connection is marked broken. A timeout or a server error leaves the connection as it was, so an issuer outage isn't mistaken for a revocation. While the connection is broken, card payments decline as `no_funding_source`, and wallet payments keep working. A new key pair restores the connection. Scenario B21 depends on this.

## Considered Options

- **A background check every five minutes (chosen).** No extra call or delay on a payment, and a revoked key stops card payments within five minutes, well inside B21's fifteen.
- **A fresh issuer token before every card payment.** A revocation is noticed at once, but every card payment makes one more call, and an issuer login outage blocks card payments while the card network itself is up.

## Consequences

- For up to five minutes after a revocation, card payments can still go through. The agent's own limits still apply in that window.
- Checking the scope also catches a key pair that was created without the agent permissions, which a plain login would miss.
