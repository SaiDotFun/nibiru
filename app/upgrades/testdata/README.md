# v2.14 upgrade test artifacts

File `app/upgrades/v2_14_0_test.go` expects deployed-compatible CosmWasm
artifacts in this directory with these exact names:

- `cw3_flex_multisig.wasm`
- `cw4_group.wasm`

These bytecode payloads are downloaded from Nibiru mainnet so the upgrade test
instantiates the same code already used by the Treasury and Hot Wallet
contracts. Do not replace them with locally rebuilt artifacts unless the test is
intentionally validating rebuilt bytecode instead of deployed bytecode.

## Downloading from mainnet

Use mainnet contract metadata to resolve the deployed code IDs, then download
the bytecode into this directory:

```bash
NODE="https://rpc.archive.nibiru.fi:443"
CHAIN_ID="cataclysm-1"

TREASURY_CW3="nibi1l8dxzwz9d4peazcqjclnkj2mhvtj7mpnkqx85mg0ndrlhwrnh7gskkzg0v"
TREASURY_CW4="nibi1zvwvtpluyak4x7u2yf5j3qxqgvmnfdgn9y7dphthleq4sylrsaesmm9dnz"

CW3_CODE_ID="$(nibid q wasm contract "$TREASURY_CW3" \
  --node "$NODE" --chain-id "$CHAIN_ID" --output json \
  | jq -r '.contract_info.code_id')"

CW4_CODE_ID="$(nibid q wasm contract "$TREASURY_CW4" \
  --node "$NODE" --chain-id "$CHAIN_ID" --output json \
  | jq -r '.contract_info.code_id')"

nibid q wasm code "$CW3_CODE_ID" cw3_flex_multisig.wasm \
  --node "$NODE" --chain-id "$CHAIN_ID"

nibid q wasm code "$CW4_CODE_ID" cw4_group.wasm \
  --node "$NODE" --chain-id "$CHAIN_ID"
```

Mainnet values observed for the v2.14 upgrade test:

| Artifact | Mainnet code ID | SHA-256 |
|----------|-----------------|---------|
| `cw3_flex_multisig.wasm` | `2` | `715ee1e374074d61da6f9f31b3c645430099368c40f2d310ecec9035ab36bbb9` |
| `cw4_group.wasm` | `1` | `2d4c79cde9765e52c69af43ef9c9ae875ec064820665ec011bea7cf45dceac52` |

The Hot Wallet contracts use the same code IDs:

```bash
HOT_CW3="nibi15wd4ac2383fq65uymu72dg4u4u60t2du545fzxeakdw3kf7hd7yqtg45z7"
HOT_CW4="nibi1pqh0j0jzasj4f7mfm7hp6dq94fcuemrl9afas4k48pw0x3j8gxysdsy4n2"

nibid q wasm contract "$HOT_CW3" \
  --node "$NODE" --chain-id "$CHAIN_ID" --output json \
  | jq '.contract_info.code_id'

nibid q wasm contract "$HOT_CW4" \
  --node "$NODE" --chain-id "$CHAIN_ID" --output json \
  | jq '.contract_info.code_id'
```

## `cw3_flex_multisig.wasm`

Mainnet code ID `2` is used by:

- Treasury CW3 contract
  `nibi1l8dxzwz9d4peazcqjclnkj2mhvtj7mpnkqx85mg0ndrlhwrnh7gskkzg0v`
- Hot Wallet CW3 contract
  `nibi15wd4ac2383fq65uymu72dg4u4u60t2du545fzxeakdw3kf7hd7yqtg45z7`

Local source reference: file
`wasm-contracts/core-cw3-flex-msig/src/msg.rs`.

Entrypoint message types:

- Struct `InstantiateMsg`
  - Field `group_addr`
  - Field `threshold`
  - Field `max_voting_period`
  - Field `executor`
  - Field `proposal_deposit`
- Enum `ExecuteMsg`
  - Variant `Propose`
  - Variant `Vote`
  - Variant `Execute`
  - Variant `Close`
  - Variant `MemberChangedHook`
- Enum `QueryMsg`
  - Variant `Threshold`
  - Variant `Proposal`
  - Variant `ListProposals`
  - Variant `ReverseProposals`
  - Variant `Vote`
  - Variant `ListVotes`
  - Variant `Voter`
  - Variant `ListVoters`
  - Variant `Config`

The 1.0.1 artifact has no `migrate` entry point. The v2.14 handler changes the
contract's Wasm admin metadata through the keeper.

## `cw4_group.wasm`

Mainnet code ID `1` is used by:

- Treasury CW4 group contract
  `nibi1zvwvtpluyak4x7u2yf5j3qxqgvmnfdgn9y7dphthleq4sylrsaesmm9dnz`
- Hot Wallet CW4 group contract
  `nibi1pqh0j0jzasj4f7mfm7hp6dq94fcuemrl9afas4k48pw0x3j8gxysdsy4n2`

Local source reference:
`wasm-cw-plus/contracts/cw4-group/src/msg.rs`.

Entrypoint message types:

- Struct `InstantiateMsg`
  - Field `admin`
  - Field `members`
- Enum `ExecuteMsg`
  - Variant `UpdateAdmin`
  - Variant `UpdateMembers`
  - Variant `AddHook`
  - Variant `RemoveHook`
- Enum `QueryMsg`
  - Variant `Admin`
  - Variant `TotalWeight`
  - Variant `ListMembers`
  - Variant `Member`
  - Variant `Hooks`

The local contract copy does not define a `MigrateMsg` type or a `migrate`
entrypoint. The v2.14 handler executes `UpdateMembers` and `UpdateAdmin` on the
Treasury CW4 group, and only updates wasm module admin metadata for the Hot
Wallet CW4 group.

## CW3 Flex Multisig Migration Artifact

Test `TestCW3FlexMultisigMigration` migrates the mainnet 1.0.1 artifact to
`cw3_flex_multisig_v2_1_0.wasm.gz`. The uncompressed v2.1.0 artifact has SHA-256
`d270cabcab0b7d73275528a28d4a5952d2c9707392cc955f7b7ce47e5c179c56`.
The test artifact was built with Rust 1.86.0 and optimized with Binaryen 116.

To refresh it, build the contract with command
`just rs optimizer build -p cw3-flex-multisig --mode release --output-dir wasm-contracts/artifacts`.
Run command `just rs wasm-check`, then compress the artifact with command
`gzip -nc wasm-contracts/artifacts/cw3_flex_multisig.wasm > app/upgrades/testdata/cw3_flex_multisig_v2_1_0.wasm.gz`.

The migration test also runs the deployed 1.0.1 artifact and the optimized
2.1.0 artifact through the v2.25.0 rollout. The v2.25.0 fixture has
uncompressed SHA-256
`69a3bbb7d5e7fd2b2393859bc6d8bb7e27210f79c60a8837c471438ce3fd123d`.
It uses the same Rust 1.86.0 and Binaryen 116 settings as the 2.1.0 fixture.
Use `cw3_flex_multisig_v2_25_0.wasm.gz` as the gzip output name when rebuilding
it.
