# When Is a Module Retired?

**Proposed decision.** Stop the module's services, detach its named stores
at a scheduled block and remove its migration records. Preserve the evidence
needed to read earlier blocks. Operators can reclaim local disk space later
by restoring a verified snapshot into an empty database.

The [first rehearsal](https://github.com/SaiDotFun/nibiru/pull/3284)
covers `authz`, `devgas` and `feeibc`. The name `Handler_v2_27` identifies
the proposed code. No activation height has been chosen.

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

Deleting keys also has a different cost. Clearing a populated tree requires
visiting its keys. Detaching it leaves the old tree on disk and omits its
root from future commitments. The application can do this without walking
the old tree.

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
| New binary opens H−1 | Old, at H−1 | Match local upgrade information to the committed name and height. Reject a skipped upgrade, an unexpected missing store or a nonempty `feeibc`. |
| Handler runs in H | Old, at H−1 | Run migrations for surviving modules. Remove the selected version records and verify the retained records. |
| Node commits H | New, at H | Confirm that the retired names are absent and that the recorded commitment at H−1 is unchanged. |
| Node restarts or restores H | New, at H | Execute the same block H+1 on both nodes and compare app hashes. |

The local upgrade file tells the loader which transition to prepare.
An old copy of that file can survive a cancelled plan. The committed
plan at H−1 supplies the independent check. Until H commits, a restart
must be able to repeat the transition from H−1.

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
historical replay. Migrate the live instance to compatible code before
retiring populated records. Rehearse the failure with the original code
and check that the old version map survives.

Other state can still refer to a retired service. Governance proposals
can contain encoded devgas messages, so retain their decoders. Keep the
old fee account address blocked against incoming transfers. The empty
`feeibc` tree says nothing about outstanding packets or balances held in
bank escrow. [IBC retirement](./15-ibc-retirement.md) needs its own inventory.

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

A clean restore copies the live trees into a new database. Keep the old
database until the restored node verifies the snapshot height, loads its
Wasm code and reproduces the next app hash. Retain an archival copy where
historical service is required. Disk space returns when the operator
removes the superseded files. Reserve retired store names because other
nodes can still have the old prefixes.

Measure both databases with the same tool and record the snapshot height
and pruning settings. A fresh restore also omits unrelated history.
The difference in directory sizes measures the total saving from the
restore. It cannot isolate the bytes attributable to these three modules.
