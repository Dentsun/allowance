---
status: accepted
---

# A checkout call refused before it reserves looks for the session's purchase again

Decided by Claude under Denton's "pick for me", confirmed by Denton, 2026-12-16. Amends ADR 0036.

## Context

`TestPayCheckout_Concurrent` failed once in release CI: of twenty `pay_checkout` calls for one checkout session, one answered `declined / seller_error / retryable` with no purchase ID while the others answered `approved`. Nothing was paid twice.

Reading the code gives one path that produces exactly that answer. A call looks for the session's purchase first (ADR 0036) and finds none, because the winning call has not reserved yet. It then reads the seller descriptor, the funding link, the owner's profile and the session. If the winner finishes in between, the shop's session is `completed`, which is not payable, so the late call returns a decline that was never recorded. It never reaches the reservation, where duplicates are caught.

So a duplicate call can get a different answer from the first call. That breaks "the same request gets the same answer", even though the money is safe.

## Considered Options

- **Look again before answering (chosen).** When a call is refused before it reserves, it looks for the session's purchase once more and, if one exists, returns that purchase's result.
- **Lock the agent before the shop is read.** Rejected: the lock would be held across several network calls, and every other payment of the agent would queue behind them.
- **Loosen the test.** Rejected: it is a safety test (one payment per request), and the behaviour is wrong, not the test.

## Decision

- Every refusal in `pay_checkout` that happens before the reservation (the descriptor, the funding link, the profile, the session read, the provider list) runs the session lookup again. A purchase found there is awaited and its result returned. Only when none exists does the call return its own refusal.
- The task that builds this first reproduces the failure. If the cause is a different one, the task stops and reports instead of applying this fix.
- The regression test completes the session by another caller between the first lookup and the session read, and checks the late call returns the stored result.

## Consequences

- A refused call makes one more database read. The paths that pay are unchanged.
- A late call for a session someone else paid (not this agent) still gets its own refusal, because there is no purchase of this agent to return.
- `pay_x402` has the same shape, though it is left unchanged here. It reserves before the paid call, but its first lookup by request ID comes before the descriptor read, the unpaid call to the seller and the chain read, and each of those can refuse before the reservation: a descriptor refusal, a transport error, a bad or unmatched `PAYMENT-REQUIRED`, the chain down, or a reply other than 402, which answers `free`. A seller that answers every unpaid call with 402 sends a late duplicate on to the reservation, which replays the first call's purchase. A seller whose unpaid reply changes once it has been paid, or a step that fails only for the late call, gives the late duplicate a different answer from the first. (Amended while building this decision: the first version said `pay_x402` had no such gap.)
