# `nibiru-std`

`nibiru-std` 1.0 is the standard library shared by Nibiru's contracts and VM.
It includes the CosmWasm contract API, storage helpers, schema macros, tests,
ownership macros, and Nibiru-specific types.

## Migrating Imports

In the contract's `Cargo.toml`, replace the old dependencies with
`nibiru-std`. Enable `schema` to generate JSON schemas and `testing` in
`[dev-dependencies]` for native multi-test integration tests.

| Old Import | New Import |
| --- | --- |
| `cosmwasm_std` | `nibiru_std::cw` |
| `cosmwasm_crypto` | `nibiru_std::crypto` |
| `cw_storage_plus` | `nibiru_std::cw_state` |
| `cw_utils` | `nibiru_std::cw_utils` |
| `cw2` | `nibiru_std::cw2` |
| `cosmwasm_schema` | `nibiru_std::cw_schema` |
| `cw_multi_test` | `nibiru_std::multi_test` |
| `nibiru_ownable` | `nibiru_std::ownable` |
| `cw_address_like::AddressLike` | `nibiru_std::ownable::AddressLike` |
| `easy_addr::addr` | `nibiru_std::addr` |

The `entry_point`, `cw_serde`, schema, and ownership macros are provided by
`nibiru-std-derive` and re-exported at the paths above. `cw3`, `cw4`, and
`cw4-group` remain independent crates under `wasm-contracts/`.

The default features enable contract support. Native VM consumers can disable
default features and enable `iterator`, `staking`, or `stargate` as needed.
The Wasm interface and existing JSON representations stay the same.

## User Addresses

Type `UserAddr` represents a 20-byte Nibiru externally owned account. It
accepts either canonical Nibiru bech32 or a `0x`-prefixed EVM address when
parsing JSON. Both forms identify the same account.

```rust
use nibiru_std::address::UserAddr;

let user: UserAddr =
    "nibi1gc24lt74ses9swkq6g7cug4e5y72p7e34jqgul".parse()?;

assert_eq!(user.to_hex(), "0x46155fAfd58660583ac0d23d8E22B9A13Ca0fb31");
assert_eq!(
    user.to_bech32_addr().as_str(),
    "nibi1gc24lt74ses9swkq6g7cug4e5y72p7e34jqgul",
);
# Ok::<(), nibiru_std::errors::NibiruError>(())
```

`UserAddr` serializes as canonical EIP-55 hex. It models the 20-byte identity
used by EVM-compatible user flows. It is not a generic CosmWasm account type.
Use a validated `nibiru_std::cw::Addr` for contract callers, CW3 multisigs, and
permission members.

## Stargate Support

The crate supplies typed constructors for Nibiru and Cosmos SDK messages that
contracts send through `CosmosMsg::Stargate`, plus matching
`QueryRequest::Stargate` request and response types. See the generated API docs
for the available modules and message types.

## Documentation and License

- [API documentation](https://docs.rs/nibiru-std)
- [Nibiru source repository](https://github.com/NibiruChain/nibiru)

`nibiru-std` is licensed under the terms in [LICENSE](LICENSE).

## Storage Transactions

Module `storage_txn` provides `StorageTransaction`, a write overlay over
read-only CosmWasm storage. Reads see pending writes; range iteration merges
pending changes over the base in key order, so `cw_state` maps and
indexes work unchanged. Nothing reaches the base storage unless the caller
commits with `txn.prepare().commit(&mut base)`.

A smart query can wrap its read-only `deps.storage` in a transaction to run
execute code and return the result, then drop the transaction so nothing
persists.

The module is ported from the private `transactions` module of
[cw-multi-test](https://github.com/CosmWasm/cw-multi-test) v1.2.0, Copyright
Confio GmbH, licensed under the
[Apache License, Version 2.0](http://www.apache.org/licenses/LICENSE-2.0).
The module documentation lists the changes from the original.

## Contract Tests

Module `multi_test` is ported from
[cw-multi-test](https://github.com/CosmWasm/cw-multi-test) v1.2.0. It differs
from the original where the original accepts or shows something that Nibiru's
Wasm keeper does not:

- Event attribute keys and values are trimmed and must not be empty. Event types
  need at least three characters. A repeated key keeps its last value.
- A reply sees events only when the submessage was a Wasm message. It does not
  see events of type `message`, and attributes are sorted by key. The events that
  `App` returns to your test keep the order in which contracts set them.
- A contract that handles a failed submessage or a failed smart query sees
  `codespace: wasm, code: N`, as on chain, not the error text. A query to an
  address without a contract still names the address. Your test gets the full
  error from `App`.
- `codespace: undefined, code: 1` stands for a failure whose code this library
  does not know. Every failure of another module, such as bank, gives this text,
  and so do some failures of the Wasm module, such as a migration without admin
  rights or of a missing contract. The chain reports the real code, so do not
  match on this text.

File `testdata/wasm_response_cases.json` lists these rules as cases. A Rust test
and a Go test in `x/wasm/keeper` both run it.

## Sudo Types and Root Queries

The sudo types are generated from this checkout's `proto/nibiru/sudo/v1`
definitions. State field `roles` uses protobuf tag 3; tag 2 and the former
`contracts` field are reserved. The generated serde implementations accept
omitted default values and additional JSON fields from the native Wasm query
allowlist. Function `sudo::query_sudo_root` uses these types and the native
service path. Empty roots and query failures grant no authority.

Regenerate these types and run the Rust import cleanup with:

```sh
just rs proto-gen --path proto/nibiru/sudo/v1
cargo test --locked -p nibiru-std
```

Command `just rs proto-gen` accepts Buf input filters and uses the pinned
plugin in `proto/buf.gen.rs.yaml`. It uses in-tree protos, copies generated
packages only after successful generation, then runs command `proto_clean`.
It does not fetch the former external Cosmos SDK or modify Go dependencies.
