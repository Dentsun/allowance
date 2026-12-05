# Contracts

`src/MockUSDC.sol` is a USDC stand-in for the local chain: an ERC-20 with 6 decimals, open mint and EIP-3009 `transferWithAuthorization`, so an agent wallet can pay by signing an authorization that the seller submits. It is one file with no imports. The reasoning is in [ADR 0013](../docs/adr/0013-mock-usdc-and-forge-std.md).

Open mint means anyone can create tokens. Never deploy it to a public chain.

## Interface

| Member | Behaviour |
| --- | --- |
| `name()`, `symbol()`, `version()`, `decimals()` | `USDC`, `USDC`, `2`, `6` |
| `totalSupply()`, `balanceOf`, `allowance`, `transfer`, `approve`, `transferFrom` | standard ERC-20 |
| `mint(address,uint256)` | anyone may call |
| `DOMAIN_SEPARATOR()` | EIP-712 domain `USDC` / `2`, from the current chain ID and the contract address |
| `TRANSFER_WITH_AUTHORIZATION_TYPEHASH()` | `0x7c7c6cdb67a18743f49ec6fa9b35f50d52ed05cbed4cc592e13b44501c1a2267` |
| `transferWithAuthorization(from,to,value,validAfter,validBefore,nonce,v,r,s)` | valid only when `validAfter < now < validBefore`; anyone may submit it |
| `authorizationState(authorizer,nonce)` | `true` once the nonce is used |

## Differences from real USDC

- Anyone can mint. There is no owner, no roles, no blacklist and no pause, and it is not upgradeable.
- No `receiveWithAuthorization`, `cancelAuthorization`, `permit` or contract-wallet (EIP-1271) signatures.
- Errors are custom errors, not revert strings.
- `transfer`, `transferFrom` and `transferWithAuthorization` revert with `InvalidRecipient` on a zero `to`, like real USDC. `mint` and `approve` still accept the zero address, where real USDC rejects it.

## Tests

```bash
make test-contracts   # builds an image, then runs forge fmt --check and forge test inside it
```

`make test-int` runs this too. `forge-std` (test only) is a git submodule, checked out by the make target on a fresh clone. One test while iterating:

```bash
docker run --rm --entrypoint forge allowance-contracts-test test -vvv --match-test test_Transfer
```

## On the local chain

`make up` deploys the token once to Anvil, from its first unlocked account, at `0x5FbDB2315678afecb367f032d93F642f64180aa3`, and prints the address. Read the name and mint with `cast` inside the Anvil container:

```bash
docker compose -f deploy/compose/compose.yml exec -T anvil cast call 0x5FbDB2315678afecb367f032d93F642f64180aa3 "name()(string)"
docker compose -f deploy/compose/compose.yml exec -T anvil cast send --unlocked --from 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266 0x5FbDB2315678afecb367f032d93F642f64180aa3 "mint(address,uint256)" 0x70997970C51812dc3A010C7d01b50e0d17dc79C8 5000000
```
