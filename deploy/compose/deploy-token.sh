#!/bin/sh
# Deploys MockUSDC to Anvil once. ETH_RPC_URL comes from the environment and is read by cast and forge.
set -eu

DEPLOYER=0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266
# The deployer's first transaction on a fresh Anvil always creates the contract here.
MOCK_USDC=0x5FbDB2315678afecb367f032d93F642f64180aa3

if [ "$(cast code "$MOCK_USDC")" != "0x" ]; then
  # No immutables, so the runtime code at the address matches the built contract byte for byte.
  if [ "$(cast code "$MOCK_USDC")" != "$(forge inspect src/MockUSDC.sol:MockUSDC deployedBytecode)" ]; then
    echo "code at $MOCK_USDC differs from the built MockUSDC: run make down, then make up" >&2
    exit 1
  fi
  echo "MockUSDC already deployed at $MOCK_USDC"
  exit 0
fi

forge create src/MockUSDC.sol:MockUSDC --unlocked --from "$DEPLOYER" --broadcast

if [ "$(cast code "$MOCK_USDC")" = "0x" ]; then
  echo "no contract at $MOCK_USDC after deploying: the deployer had already sent a transaction, so the address differs. Run make down, then make up" >&2
  exit 1
fi
echo "MockUSDC deployed at $MOCK_USDC"
