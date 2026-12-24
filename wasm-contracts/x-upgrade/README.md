# x-upgrade

The contract owns upgrade requests, completed-upgrade history, module versions,
and protocol version. Nibiru preserves the native upgrade message and query
interfaces through the Go module in `x/upgrade`.

See [the implementation specification](../../spec/08-contract-owned-upgrades.md)
for the authority model, enabling migration, and acceptance requirements.

Governance calls `schedule` and `cancel` through authenticated native adapters.
The current `x/sudo` root controls configuration, self-migration, and admin
changes. The contract stores no root owner. Native lifecycle operations use the
CosmWasm `sudo` entry point and trust the native host and root-controlled host
facilities.

A time request stores a target in consensus Unix nanoseconds. At the first
eligible block, selection fixes `height + activation_delay_blocks`. The default
is 1,000 blocks and the minimum is two. Changing policy afterward does not move
that fixed height. There is one pending request; another governance-approved
request replaces it.

## Build and Test

```sh
cargo test -p x-upgrade
just rs optimizer build --manifest-path Cargo.toml -p x-upgrade --output-dir wasm-contracts/artifacts --mode release
```

## Addresses and Release Provenance

The Chain contract uses `Instantiate2` with a stable module creator and salt.
The Wasm checksum determines its initial address. Initialization uses
`fixMsg=false`, so different genesis values do not change that address.
The keeper method `PredictContractAddr` computes the initial address through
the bound Wasm bridge without querying chain state.

A fresh chain, including a localnet, uses the binary's embedded build. Changing
that build changes the predicted initial address without requiring a salt
change. After deployment, Wasm migrations replace the code at the existing
address. The keeper uses its stored address and the Wasm creator index to find
that deployment; it does not replace it with a prediction for a later build.
Genesis import likewise preserves the exported contract and address.

`x/upgrade/x_upgrade.wasm.gz` contains the v2.23.0 bootstrap Wasm. The command
`just rs wasm-embed-check` verifies the uncompressed Wasm and the Go constant
against the pinned release checksum. Ship updated Wasm through an explicit
versioned upgrade that preserves the original bootstrap artifact. If a later
binary needs a different fresh-genesis build, keep it separately versioned and
retain the original artifact for the historical handler.

## Module retirement in v2.27

Before scheduling v2.27, the current x/sudo root authorizes the existing
x-upgrade instance to migrate itself. The uploader must allow that address
to use the new code. Check the address, admin, checksum and upgrade snapshot
after migration. The new code preserves module versions until the registered
handler calls `delete_module_versions` through the keeper's sudo adapter.

The handler checks the installed checksum against `ContractWasmV227SHA256`
in `x/upgrade/wasm.go` before running migrations. The release optimizer command
above builds the test fixture. Package it with
`gzip -9n -c wasm-contracts/artifacts/x_upgrade.wasm > app/testdata/x_upgrade_v2_27.wasm.gz`.
Keep the bootstrap archive unchanged.

The `history` query uses an exclusive `(height, name)` cursor, limit 1 to 200,
and optional descending order. Name lookup returns the earliest matching
record, preserving legacy behavior even if imported history contains duplicate
names. Module-version updates merge supplied entries rather than deleting
omitted modules.

## Operator Queries

Use the status command first when investigating an upcoming upgrade:

```sh
nibiru query upgrade status
nibiru query upgrade plan
nibiru query upgrade params
nibiru query upgrade history --reverse --limit 20
nibiru query upgrade history --start-after-height 1234 --start-after-name v2.22.0
nibiru query upgrade applied-record v2.22.0
nibiru query upgrade module_versions upgrade
```

Command `status` reports `none`, `pending_time`, `scheduled`, or `failed` and
joins contract state with any native terminal-failure record at the same
committed height. It shows the original time as RFC 3339 UTC and preserves
exact `target_time_unix_nanos` in the pending record. A `pending_time` request
has no execution block yet; `plan` exposes only the concrete height-based plan
used by existing node tooling. Command `params` shows `gov_authority` and the
warning interval in blocks.

Completion history uses an `IndexedMap` with primary key `(block_height, name)`
and a nonunique name index. Pagination works in either direction with an
exclusive height/name cursor, including multiple names at the same height.
Name lookup preserves the earliest legacy completion if an imported history
contains duplicate names. Command `applied-record` returns the name and
`block_height` directly, without requiring an archive RPC to return an old
block header. The existing `applied` command retains its block-header behavior.

The contract schema uses `block_height`, `gov_authority`, and
`target_time_unix_nanos`. Native SDK protobuf messages and queries retain their
existing `height` and authority fields. Go translates at that boundary;
Cosmovisor still receives an ordinary height-based `upgrade-info.json` file.

## State Ownership and Native Compatibility

The enabling handler copies and verifies the plan, completion history, module
versions, and protocol version in the contract before deleting their four
legacy key families. It then publishes the contract address marker. Subsequent
native lifecycle operations use the contract, including the writes that occur
after the upgrade handler returns. No live native mirrors of those families
remain. Wasm genesis exports their raw state.

Go retains historical legacy reads, pre-cutover access, IBC proof storage,
native migration execution, binary-switch files, and ABCI protocol integration.
It also keeps an exceptional failure record when a failed VM call cannot
persist its own result. These requirements add integration code; this first
version moves state and scheduling policy without claiming a net reduction in
Go source. A failed state import stops the enabling upgrade rather than marking
it completed with the contract unavailable. The independent consensus-contract
bootstrap can retain its native parameter fallback.

## Retiring module versions

The native handler calls `DeleteModuleVersions` with the exact module names
being retired. A module name can differ from its store key. The handler must
also omit those names from the version map it returns to `ApplyUpgrade`.
`set_module_versions` still merges updates and preserves omitted entries.

The bootstrap Wasm lacks the `delete_module_versions` sudo message. If any
target version exists, migrate the active contract to a compatible revision
before running the handler. Keep the original bootstrap bytes for replay.
The keeper skips sudo if every target is absent. Otherwise it verifies the
complete remaining version list in a cache before committing the deletion.
