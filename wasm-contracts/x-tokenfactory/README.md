# Token Factory System Contract

This contract owns the denoms, admins, and parameters of `x/tokenfactory`.
Bank still owns balances, supply, and denom metadata. The Wasm registry
identifies the canonical instance for role `x/tokenfactory`. Until an instance
holds that role, the Go module keeps its own state and behavior.

## Messages

Existing protobuf messages keep their type URLs. The Go module forwards each
one to the contract as the account that signed it, charges that account for the
gas, and emits the same typed events as before.

| Protobuf message | Contract action | Who may send it |
| --- | --- | --- |
| `MsgCreateDenom` | `create_denom` | gov, sudo root, `tf_oper` |
| `MsgChangeAdmin` | `change_admin` | denom admin |
| `MsgMint` | `mint` | denom admin |
| `MsgBurn` | `burn` | denom admin |
| `MsgSetDenomMetadata` | `set_denom_metadata` | denom admin |
| `MsgSudoSetDenomMetadata` | `sudo_set_denom_metadata` | sudo root, `tf_oper` |
| `MsgBurnNative` | `burn_native` | any account, for its own coins |
| `MsgUpdateModuleParams` | `update_params` | gov |

The contract reads the sudo root and roles through the allowlisted query
`/nibiru.sudo.v1.Query/QuerySudoers`. It reads bank metadata from bank storage
to refuse a denom that something else already claimed.

## Host Operations

The contract returns custom messages for the bank operations it needs:

```json
{"mint":{"denom":"tf/nibi1.../nusd","amount":"1","to":"nibi1..."}}
{"burn":{"denom":"tf/nibi1.../nusd","amount":"1","from":"nibi1..."}}
{"set_denom_metadata":{"metadata":{"base":"tf/nibi1.../nusd"}}}
```

The host accepts them only from the registered instance. It mints only `tf/`
denoms, burns other coins only from the signer, refuses module and blocked
accounts, and validates metadata with the bank rules.

## Storage

Host code reads these keys directly:

- `params`: `{"denom_creation_gas_consume":"4000000"}`
- `admins` (map): full denom to admin address. An empty admin means that nobody
  can mint, burn, or edit the denom.
- `authority`: the account that may update the parameters.

At activation the instantiate message sets `authority`, and the host imports
`params` and `admins` as raw records. It then compares every record with the Go
state and deletes the Go state.

## Differences From the Go Module

- A subdenom that bank metadata validation rejects, such as one with a space,
  cannot be created. The Go module registered it, but nobody could mint it.
- Admins are stored in lowercase. An address in uppercase bech32 names the same
  account as its lowercase form.
- An admin that is itself a module account can burn its own coins.
- Contract errors carry the `wasm` codespace instead of `tokenfactory`.

## Tests

```sh
cargo test -p x-tokenfactory
# From the repo root, build the artifact that the Go tests load.
just rs optimizer build --manifest-path Cargo.toml -p x-tokenfactory --output-dir wasm-contracts/artifacts
go test ./x/tokenfactory/...
```

`TestContractMatchesModule` sends the same messages to the Go module and the
contract and compares responses, events, bank state, and exported genesis. It
skips when the artifact is missing.
