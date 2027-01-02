# Contracts <!-- omit in toc -->

- [Core Contracts](#core-contracts)
- [Example Contracts](#example-contracts)
- [Utility Contracts](#utility-contracts)

---

## Workspace guide

This directory contains Nibiru CosmWasm contracts. The root Cargo workspace
also includes reusable Rust crates under `lib/`. See the
[Rust contract workspace specification](../spec/04-rust-contract-workspace.md)
for the workspace map and root Rust commands.

## Core Contracts

- [**core-token-vesting**](./core-token-vesting/README.md)
- [**core-token-vesting-v2**](./core-token-vesting-v2/README.md)
- [**x-consensus**](./x-consensus/README.md): Consensus params and
  chain-wide commit timing for Nibiru BFT, embedded in `nibid`.
Each maintained contract owns its usage reference in its package `README.md`.
Keep instantiate, execute, and query examples beside the Rust message types
they document. Put public Nibiru website content in [`docs/`](../docs/) only
when it is ready to publish.

## Example Contracts

- [**nibi-stargate**](./nibi-stargate/README.md): Example smart contract that showcases how to use the Nibiru standard (nibiru-std) library to execute `CosmosMsg::Stargate` transactions for the token factory module.

## Utility Contracts

These are reference building blocks. Nibiru does not deploy or operate them.

- **lockup**: Smart contract that enables users to lock or bond tokens for arbitrary durations. This contract can be used as a building block in combination with a contract like `incentives` to implement liquidity mining incentives or other yield mechanisms. Only the account that created a lock can start unlocking it and withdraw its funds.

- **incentives**: Rewards locks that stay locked for longer than `min_lockup_blocks` after the epoch ends. For a minimum of 50 blocks, a lock must stay locked for at least 51 more blocks. Claiming later does not change eligibility. A withdrawn lock still counts for the epochs it qualified for, so users can claim those rewards before or after they withdraw the lock.
