---
status: accepted
---

# Allowance is a tool people run themselves; anything hosted is a testnet demo

Decided by Denton, 2026-12-11.

## Context

Allowance was built as one of three systems that show off together. It is hard to use outside that setup, and Denton wants it to be an open source tool that other people can run and build into their own apps to experiment with agent payments.

## Considered Options

- **A self-hosted tool, with a hosted testnet demo (chosen).** Each operator runs their own gateway and holds their own keys and money.
- **A hosted product.** Rejected: the project would hold other people's keys and money, which needs security, support and compliance work it is not set up for.

## Decision

- People run the gateway themselves. The repository's default branch holds the general tool, not a version tied to the other two systems.
- Anything this project hosts is a demo on test money (hosted mode, ADR 0053).
- Test money and real money differ only by configuration (ADR 0087 is the switch).
- The three-system setup keeps working, as one example of using the tool.

## Consequences

- The README describes the project as experimental and says who holds the keys: the operator.
- Paths that can touch real keys or cards are held to a higher bar than "testnet only" allowed before.
