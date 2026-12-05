---
status: accepted
---

# MockUSDC, forge-std and the deploy step

Picked by Claude on Denton's delegation, 2026-12-05.

The agent wallets pay in USDC by signing an EIP-3009 authorization that the seller submits. The local chain (Anvil) has no USDC, so the stack needs a stand-in with the same payment interface. Shop3 needs the same token, so this ADR fixes the interface, and Shop3 copies the file.

## Decision

**`MockUSDC`** is one hand-written file, `contracts/src/MockUSDC.sol`, that imports nothing (no OpenZeppelin). It has no constructor arguments, no owner and no roles.

| Member | Behaviour |
| --- | --- |
| `name()`, `symbol()`, `version()`, `decimals()` | `"USDC"`, `"USDC"`, `"2"`, `6`. One base unit is one micro in the gateway |
| `totalSupply()`, `balanceOf`, `allowance` | standard ERC-20 |
| `transfer`, `approve`, `transferFrom` | standard ERC-20 |
| `mint(address,uint256)` | open to anyone |
| `DOMAIN_SEPARATOR()` | EIP-712 domain `USDC` / `2`, computed on each call from `block.chainid` and the contract address |
| `TRANSFER_WITH_AUTHORIZATION_TYPEHASH()` | the EIP-3009 type hash |
| `transferWithAuthorization(from,to,value,validAfter,validBefore,nonce,v,r,s)` | selector `0xe3ee160e`; anyone may submit it, so the seller pays the gas |
| `authorizationState(authorizer,nonce)` | `true` once that nonce is used |
| event `AuthorizationUsed(authorizer,nonce)` | |
| errors | `AuthorizationNotYetValid`, `AuthorizationExpired`, `AuthorizationAlreadyUsed`, `InvalidSignature`, `InvalidRecipient`, `InsufficientBalance`, `InsufficientAllowance` |

`transferWithAuthorization` checks, in this order: `block.timestamp > validAfter`, `block.timestamp < validBefore` (both strict, so a timestamp equal to either bound is rejected), the nonce is unused for `from`, then the signature. A signature is rejected when `s` is in the upper half of the curve order, when `ecrecover` returns the zero address, or when the signer is not `from`. Only then is the nonce marked used, `AuthorizationUsed` emitted and the balance moved. If the balance is too low or `to` is the zero address (`InvalidRecipient`, as in Circle's token), the whole call reverts, so the nonce stays unused. The order and the strict bounds follow Circle's `EIP3009.sol` in `circlefin/stablecoin-evm` (read 2026-12-05). In Circle's `FiatTokenV2` the domain version is the fixed string `"2"`; the name is set when the token is initialised. I did not check which name Circle's testnet token uses.

- **Domain `USDC` / `2`**, the same as Shop3's mock, so a combined setup can share one token.
- **Open mint.** Anyone can mint, so the contract is for the local chain only and is never deployed to a public one.
- **Left out:** `receiveWithAuthorization`, `cancelAuthorization`, `permit`, contract-wallet (EIP-1271) signatures, blacklist, pause and roles. Nothing in the gateway uses them.

**`forge-std` v1.17.0**, as a git submodule at `contracts/lib/forge-std`, pinned to commit `f3dae6e6ee381f25eb6a246f7da9b85c91a68219`. It is used by the tests only: `MockUSDC.sol` does not import it. Docs: https://github.com/foundry-rs/forge-std and https://getfoundry.sh (read 2026-12-05).

**`solc` 0.8.39**, pinned in `contracts/foundry.toml`. It is the version the pinned Foundry image selects; `forge` downloads it while the image builds.

**Deploy step.** A one-shot Compose service, `token-deploy`, runs `forge create` from Anvil's first unlocked account (`0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266`) with `--unlocked`, so no private key appears in the repo. That account's first transaction always creates the contract at `0x5FbDB2315678afecb367f032d93F642f64180aa3`. The script skips the deploy when the runtime code at that address equals the built `MockUSDC` (compared with `forge inspect`), because Compose runs a one-shot service again on every `up`. Different code at the address, such as an old build after the source changed, fails the script with a message to run `make down` first. The script prints the address on its last line (`make up` shows it). The gateway waits for the service to finish. It does not need the token yet, but Compose exits non-zero from `up --wait` when a one-shot service exits and nothing depends on it.

**Contract tests** run in a Docker image built from `deploy/compose/contracts.Dockerfile` (target `test`), through `make test-contracts`; `make test-int` depends on it. There is no bind mount, so there is no path conversion on Windows and no root-owned files on Linux. Foundry runs only through the image from ADR 0009; nothing is installed locally.

## Considered Options

- **Hand-written `MockUSDC` (chosen).** About a hundred lines, one file, nothing to pin besides the compiler.
- **OpenZeppelin's ERC20, EIP712 and ECDSA.** Rejected: a second Solidity dependency to pin and keep in step, for about a hundred lines of mock.
- **Copy Circle's FiatToken source.** Rejected: a proxy, roles, blacklist and pause, and an older compiler, none of which the gateway needs.
- **Pre-load the token through an Anvil genesis or state file.** Rejected: there would be no deploy step to show, and the bytecode would be committed as data.
- **For forge-std: a vendored copy, Soldeer, or no test library.** A vendored copy puts thousands of lines of someone else's code in the tree and hides the version; Soldeer is a new package manager to pin for one library; without forge-std there are no `vm.sign`, `vm.warp` or `expectRevert` cheat codes, and signature and time-bound tests are not practical. A submodule pins an exact commit and the Makefile checks it out.

## Consequences

- Shop3 copies `contracts/src/MockUSDC.sol` unchanged.
- The fixed address holds only while the deploy is the deployer's first transaction on the chain. If anything else came first, the script stops with a message; `make down` then `make up` fixes it.
- The first `make test-int` on a fresh clone needs the network, to check out the submodule and to let `forge` download `solc`.
- Anvil's state is not persisted, so `make down` and `make up` redeploys the token at the same address.
- A later task that adds the token address to the gateway's config can read it from this ADR and the script's output.
