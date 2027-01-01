# When Is a Module Retired?

The [v3.0.0 upgrade](../app/upgrades/v3_0_0.go) combines the switch to flat
storage and module retirement at one scheduled height. On `cataclysm-1`
and `nibiru-testnet-2`, the node imports all 28 stores from the last IAVL
block. This candidate retires `authz`, `crisis`, `devgas`, `feeibc`, `feegrant`
and the native `oracle` alongside the six [IBC stores](./15-ibc-retirement.md). The first flat
block keeps 16 stores. The handler removes eleven module versions because
interchain accounts owns two stores.

The [first rehearsal](https://github.com/SaiDotFun/nibiru/pull/3284)
covered only `authz`, `devgas` and `feeibc`. The examples below use that
smaller set to show why a store and a module version need separate checks.

The native oracle supplied validator votes before v2.12.0. The Sai oracle
uses a Wasm adapter, which still serves the EVM precompile at `0x0801`.
The old oracle module address stays blocked in the bank. Crisis messages
can no longer trigger invariant checks. A zero-height export still checks
all registered invariants before changing state. The node retains the
protobuf and Amino registrations for historical messages.

## Operator Changes at v3

Remove `--inv-check-period` and `--x-crisis-skip-assert-invariants` from
the v3 start command. Earlier binaries still accept these flags. The v3
node no longer runs the crisis checks at genesis or at block intervals.
A zero-height export still runs the checks.

The optional Rosetta HTTP server and the `[rosetta]` section of
`app.toml` are gone. Move clients that use that listener to another
integration before switching binaries. The Cosmos REST and gRPC servers
use separate listeners.

## What an Empty Store Contributes

A *module* supplies application behavior. A *store* holds key-value pairs.
Nibiru keeps each persistent IAVL store in a versioned tree. The tree's
*root hash* summarizes its contents. The *app hash* commits to a collection
of named roots. The [commitment calculation](../lib/cosmos-sdk/store/types/commit_info.go)
orders the entries by store name and computes a Merkle root over the map.

Consider a chain with just two stores. Let B denote the root of the bank
tree and E the root of an empty tree. Hold every bank balance fixed.
Table 1 shows the entire input map for each experiment. Each row starts
from the same initial state.

| Table 1. Operation on an empty fee store | Map committed by the chain | Number of entries |
| --- | --- | ---: |
| Disable the fee service | `{bank: B, feeibc: E}` | 2 |
| Delete every key in the fee store | `{bank: B, feeibc: E}` | 2 |
| Detach the fee store | `{bank: B}` | 1 |

The first two rows have the same app hash. In the third row, the leaf
for `feeibc` disappears. A validator that still includes that leaf will
compute a different app hash even though both validators report identical
balances. Store size tells us little about the consequences of removal.

The first flat commit removes the records and summaries of the retired stores.
Cleanup of the old IAVL trees runs separately in the background.

## What Changes at the Upgrade Height?

Let H be the first block under the new rules. *Commit information* records
the named roots for a particular height. A *module version* is a separate
integer that tells the migration code which schema a module has reached.
It lives inside application state. Deleting a root from the next commitment
does nothing to this integer.

Table 2 follows one node through the transition. Read down the first column
in time order. The second column identifies the last durable commitment.
The third gives the check that must pass before the node proceeds.

| Table 2. Point in execution | Last committed layout | Required check |
| --- | --- | --- |
| Old binary stops before H | Old, at H−1 | Record the app hash and the scheduled plan. |
| New binary opens H−1 | Old, at H−1 | Read the committed plan. Verify all 28 stores and check that `feeibc` is empty. |
| Handler runs in H | Old, at H−1 | Check the installed x-upgrade checksum. Run migrations for surviving modules. Remove the selected version records and verify the retained records. |
| Node commits H | New, at H | Confirm that the retired names are absent and that the recorded commitment at H−1 is unchanged. |
| Node restarts or restores H | New, at H | Execute the same block H+1 on both nodes and compare app hashes. |

The committed plan at H−1 determines when the switch runs. A stale
`upgrade-info.json` file cannot trigger it, and a local skip setting cannot
cancel it. Until H commits, a restart must be able to repeat the transition
from H−1.

A tempting shortcut is to rewrite the store list recorded for H−1 to
match the new binary. That would change the hash computed from the
historical record. A client holding the original commitment could no
longer verify that record. The test therefore compares the saved
commitment before and after the transition.

## Which Names Should Disappear?

Inventory the active services, store names, module versions and account
permissions separately. In the first rehearsal the three store names
happen to equal the module names. That correspondence is specific to this
upgrade. An application with several stores per module needs an explicit
mapping.

A local rehearsal started a fresh chain with the [old application](https://github.com/SaiDotFun/nibiru/tree/20fc357baf83f3b95f6fce9e74c070a701684d89/app).
All three trees existed, yet only `authz` and `devgas` had version records.
A chain that previously ran the fee module can also have a `feeibc` record.
The handler must tolerate an absent record while still checking that the
expected tree exists.

The following example includes that third record. Each number is a schema
version. The bank entry represents a surviving module.

```text
Before    authz 2    bank 4    devgas 1    feeibc 1
After                bank 4
```

Writing just `bank 4` through a setter that merges entries leaves the
other three records intact. The [version deletion operation](https://github.com/SaiDotFun/nibiru/pull/3283)
removes those names explicitly. The handler first checks that none of
them appear in the migration result. The normal setter can then merge
that result without restoring a retired name.

Both the native keeper and the [upgrade X contract](./08-contract-owned-upgrades.md)
must support this operation. Preserve the bootstrap Wasm bytes used by
historical replay. The handler checks `ContractWasmV3SHA256` before
changing any module version. A mismatch leaves the old version map intact.

Other state can still refer to a retired service. Governance proposals
can contain encoded devgas messages, so retain their decoders. Keep the
old fee account address blocked against incoming transfers. The empty
`feeibc` tree says nothing about outstanding packets or balances held in
bank escrow. The upgrade leaves those bank records alone.

## Which History Can a Node Serve?

A node exporting an old height needs every store committed at that height.
The [layout checks](https://github.com/SaiDotFun/nibiru/pull/3282) reject
an incompatible export, snapshot or rollback. Use a matching historical
binary and a database that still has the requested versions. A matching
layout alone cannot recover pruned data.

The combined rollback command can check the application before changing
consensus state. A standalone consensus process cannot inspect the
application database. Treat the two databases as a pair when recovering
a node. A preflight check cannot make two independent writes atomic.

## When Does Disk Space Return?

After the switch, new blocks advance while the node indexes older heights
backward from H−1. [Background cleanup](../app/server/flatshadow/cleanup.go)
releases expired or verified ranges once readers finish. It retains the data
needed for H−1 until the second comparison passes. The twelve stores disappear
from the live commitment at H even while their old IAVL data remains on disk.
