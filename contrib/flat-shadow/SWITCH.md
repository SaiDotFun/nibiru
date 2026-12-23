# Switch a Node from IAVL to the Flat Store

**For localnets only.** The switch stays limited to localnet chains until the
maintainers decide otherwise. Mainnet and testnet nodes refuse the flags that make
the copy or switch to it, and all flags in this guide are off by default.

A node can copy its application state into the flat store while it runs, and
then change over to that copy at a chosen height. This guide is for the
operator of such a node.

Flag `--flat-switch-height` needs a chain ID that starts with `nibiru-localnet-`.
Flag `--flat-shadow`, which only makes the copy, refuses mainnet and chain IDs that
start with `nibiru-testnet-`.

In this guide, `U` is the switch height, the first block that runs on the flat
store. Block `U-1` is the last one on IAVL. **Unverified** marks a statement
that the code in this repository does not prove.

## The Steps

1. Choose `U` and start every validator with the flags below. The node is down for
   one restart.
2. The node imports its state into `data/flat.db`, follows each block, and
   compares the copy with IAVL. It keeps running on IAVL.
3. Run command `nibid flat-status` until it reports that the node is ready.
4. The node stops after block `U-1` with exit code 75, and its supervisor starts it
   again with the same flags.
5. That start checks the copy, finishes the switch, and runs block `U` on the flat
   store. The node is down for the check. It is down longer if the comparison was
   not complete, and for a whole import if there is no usable copy.
6. Keep `data/application.db` until you have read
   [When to Delete `application.db`](#when-to-delete-applicationdb).

## What to Set

```sh
nibid start --flat-shadow --flat-switch-height U
```

- All validators need the same `U`, because the flat store changes the app hash.
- Choose `U` well after the import and the comparison can have finished. A node
  whose copy is not ready still stops at `U`, and then does the missing work
  while it is down.
- Without `--flat-switch-height` the node makes a copy but does not compare it
  with IAVL and writes no status. Set both flags from the beginning.
- Do not choose the height of a planned chain upgrade. The node refuses to switch
  there. Command `nibid flat-status` says so while the node still runs. Restart
  all validators with a later `--flat-switch-height`.
- To cancel before `U`, restart without `--flat-switch-height`. Do this on all
  validators.

After the switch, a record in `flat.db` decides which store the node uses. You
can keep the two flags or remove both. A different switch height is refused. Do
not add `--flat-store` while `--flat-switch-height` is set, because the node
refuses that pair.

A node that ran block `U` on IAVL refuses to switch. See
[If a Node Missed the Switch](#if-a-node-missed-the-switch).

## Disk and Time

The time and disk space for a node of mainnet size are not measured yet.

The code sets these limits:

- The import needs 10 GiB of free disk space, also when it runs at the stop.
- Below 5 GiB of free space the node deletes the copy and continues on IAVL.
- Blocks that wait to be copied may use up to 32 GiB in `data/flat-journal.db`.
  At that limit the node also gives the copy up.
- During the import and the comparison, a checkpoint of `application.db` keeps
  old files on disk that would otherwise be deleted. On GoLevelDB a snapshot does the
  same with replaced and deleted entries.
- A slow disk delays a commit by at most 100 ms, and the last 100 commits by about
  5 s in all. Later blocks wait in memory, and the log says `blocks wait in memory for
  the journal of the flat copy` with their number.
- The node gives the copy up when 1000 blocks or 64 MiB wait in memory.

Giving the copy up does not stop the node. The log says
`the flat copy stopped; the node is not affected`, and repeats every 10 minutes
that there is `still no usable flat copy`. Restart the node to import again.

While the node is down for the switch it reads all files of the copy, applies
the last blocks, and checks them. If the comparison was not complete, it also
compares the whole state. If the copy is unusable, it imports the state again.
Flag `--flat-switch-compare` forces the comparison of the whole state.

## Read `nibid flat-status`

Run the command on the node's machine while the node runs. It opens no database.
It prints one line of JSON. The exit code is 0 only if the node is ready:

```json
{"time":"...","switch_height":168,"node_height":116,"copy_height":116,"ready":true}
```

`copy_height` is the last block that was compared with IAVL. During the import
both heights are 0. Compare `switch_height` on all validators.

If the node is not ready, field `missing` says why:

- `the flat copy is still being imported`: Wait.
- `the whole flat copy has not been compared with IAVL yet`, or
  `the flat copy has not been compared with IAVL yet`: Wait. The first
  comparison reads the whole state.
- `the flat copy has not been checked against its own hashes yet`: Wait.
- `the flat copy or its comparison is more than 100 blocks behind the node`:
  Wait if `copy_height` gains on `node_height`. If it does not, look for errors
  in the log. After 10 minutes without progress the node logs
  `the flat copy stands still`. Restart it if that goes on.
- `a block of the flat copy could not be compared with IAVL, see the errors in
  the log`: The node tries again by itself. The log names the cause.
- `blocks wait in memory for the journal of the flat copy, because the disk is slow`:
  Wait. If it goes on, find out what else uses the disk.
- `the check of the flat copy failed, restart the node to try again`: Restart.
- `there is no usable flat copy, restart the node to import it again`: Remove
  the cause that follows in the message, such as a full disk, and restart.
- `this node cannot switch, because a comparison found a wrong flat copy`: See
  [If the Node Refuses to Switch](#if-the-node-refuses-to-switch).
- `a chain upgrade is planned: upgrade "..." runs at height U`: Restart all
  validators with a later `--flat-switch-height`.

Three answers come without JSON and with exit code 1:

- `no node with --flat-shadow and --flat-switch-height has run here`: Check the
  flags and `--home`.
- `the last status is ... old`: The node is stopped, hangs, or runs without the
  flags. This is also the answer while a node finishes the switch at its start.
- `this node has switched, its state is in the flat store`: Nothing is left to do.

## The Stop at `U-1`

After block `U-1` the node logs `stopping to switch to the flat store`, stops,
and exits with code 75. If it has not stopped after 2 minutes, it ends itself
with the same code. If the next start has more to do than the usual check, an error in
the log names the work, for example an import that takes longer and needs 10 GiB of
free disk space.

Restart each node as soon as it exits. Do not wait for the other validators, and do
not turn the automatic restart off. Some validators can stop while others still lack
block `U-1`, and those get it from a node that has started again. If nobody restarts,
the chain can stand still there.

The chain pauses at the switch while the nodes restart. On a small localnet with four
validators that took 7 to 12 s. It takes longer if restarts are slow or a node has to
import its state first.

A node that is still catching up through `U` can exit with another failure
instead. Start it again in the same way.

### systemd

The service must restart after a failure. `Restart=on-failure` and
`Restart=always` do that. `Restart=no`, the default of systemd, leaves the node
down. The unit in the
[systemctl guide](../../docs/run-nodes/full-nodes/systemctl.md) has
`Restart=on-failure`. Add the flags to its `ExecStart` line.

Also set `TimeoutStopSec=90` in the unit. Command `systemctl stop` kills a node that
needs longer than this limit, and an orderly stop with a flat copy can take about
55 s. Some systems have a default of only a few seconds. The stop at `U-1` does not
depend on the limit, because the node ends itself there.

If the disk does not take the waiting blocks within 10 s of a stop, the log says `the
node stops before the journal of the flat copy has every block; the next start imports
the state again`.

If the start after the stop fails, systemd tries again until it reaches the start
limit of the unit. Read the first error in the journal, and stop the service
while you remove the cause.

### Cosmovisor

Cosmovisor does not start the node again after exit code 75. It exits with code
1 itself, and its own service has to restart it. Setting
`DAEMON_RESTART_AFTER_UPGRADE=true` does not help, because it applies only to
chain upgrades. The unit in the
[Cosmovisor guide](../../docs/run-nodes/full-nodes/cosmovisor.md) has
`Restart=on-failure`, which is enough. Cosmovisor started by hand in a terminal
stays down.

**Unverified:** The behavior of systemd and Cosmovisor 1.7.1 was checked by reading
only, in the systemd 262 manual and the Cosmovisor source. No run used either of
them. In localnet runs, nodes stopped with code 75 and switched when a script
started them again.

## If the Node Refuses to Switch

The start fails and the node stays down. Its state is safe in `application.db`
at height `U-1` until the switch is complete.

- `this node cannot switch, because a comparison found a wrong flat copy`: File
  `data/flat-copy.differs` records the difference. Keep a copy of it for the
  developers. Then delete that file and `data/flat.db`, and start with the same
  flags. The node makes a new copy.
- `the switch to the flat store did not finish. Nothing is lost`: Remove the
  cause at the end of the message, then start with the same flags. If the disk
  cannot read the copy, the message asks you to move `data/flat.db` away.
- `not enough free disk space for the flat copy`: The node has to import again.
  Free at least 10 GiB and start with the same flags.
- `a chain upgrade is planned: upgrade "..." runs at height U; choose a later
  height, the same on all validators`: Agree on it with the other validators.
- `--flat-shadow did not create .../flat.db`: The directory comes from somewhere
  else and may be a node's state. Find out what it is before you move it away.

The log line `importing the stopped application again` is not a refusal. The
copy was unusable, and the node is replacing it before it switches.

## If a Node Missed the Switch

**Unverified:** These steps passed one test on a small app. Nobody has tried them on a
network.

A node without `--flat-switch-height`, or with a height that is too late, runs block
`U` on IAVL while the others run it on the flat store. It then has another app hash
and cannot accept block `U+1`. Its log says `wrong Block.Header.AppHash` or
`CONSENSUS FAILURE!!!`. The process can keep running without new blocks. A start with
the right flags fails with `the IAVL store is past the switch height: it is at U, the
flat store starts at U`.

The steps are for a node whose `application.db` is at `U` exactly, on a chain where
the other validators switched at `U`. If the error names a higher height, do not
follow them, because the chain went on with IAVL.

1. Stop the node. Leave file `data/priv_validator_state.json` as it is. It keeps the
   validator from signing a height twice.
2. Run command `nibid rollback` without flag `--hard`. It must report height `U-1`.
   Block `U` stays in the block store, so the node can run it again. If the command
   is interrupted, run it again.
3. Start with `--flat-shadow --flat-switch-height U`. The node imports
   `application.db` at `U-1`, which needs 10 GiB of free disk space. Then it switches,
   runs block `U` on the flat store, and catches up. The error line `importing the
   stopped application again` is expected here.
4. Check that command `nibid flat-status` prints `this node has switched, its state is
   in the flat store`. Its exit code is 1 in this case. Then check that the validator
   signs new blocks.

[State sync](#add-a-node-after-the-switch) is the other way. It needs a node that
serves snapshots, and the node has no blocks from before the snapshot. Keep
`data/priv_validator_state.json` for a validator there too.

## A Node on GoLevelDB

The live copy and the switch work with `application.db` on GoLevelDB or on Pebble.
The import differs. If the node restarts during the import, the import continues on
Pebble but starts over on GoLevelDB. Plan no restart until the log says `imported live
state`.

**Unverified:** Only small data has been tested on GoLevelDB. The time of an import on
a large node is not measured.

If the import does not finish before `U`, the node still stops after block `U-1`. The
next start imports from the stopped `application.db`, and the node is down for the
whole import. Convert to Pebble first if the node cannot stay up long enough. Flag
`--flat-old-heights` also needs Pebble.

There are two ways to convert:

- Stop the node and run command `nibid convert-db`.
- Start it once with flag `--db-convert`. The node converts, then runs.

Both convert all databases of the node, and the node is down meanwhile. The largest
database decides how long that takes. In one measurement on a busy machine, 3.1 GiB
took 51 s. The copies need about as much free disk space as the originals.

The originals stay as `NAME.db.goleveldb-old`. The node removes them at a start that
follows a clean stop, once it has committed a block on Pebble. RocksDB cannot be
converted.

## Pruning and Old Heights

The flat store follows the node's pruning settings. The live copy has its own
history, which begins at the height of its import. After the switch the node
therefore answers queries from the later of these two heights on:

- The height of the import.
- The oldest height that the pruning settings keep.

The two databases are pruned separately. A height that you pruned from
`application.db` by hand can still be in `flat.db`.

For heights before the import, start the node with flag `--flat-old-heights`. It
opens the old `application.db` read-only and answers from it. That database is
not pruned after the switch, so it can also answer heights that the pruning
settings no longer keep.

The flat store has no IAVL proofs. With `--flat-old-heights` the node gives proofs
for heights through `U-1` that `application.db` still has. For later heights there
are none.

After the switch, commands `nibid export` and `nibid prune` refuse to run.
Command `nibid tendermint bootstrap-state` needs flag `--height`.

## Add a Node After the Switch

A new node joins by state sync, from a snapshot that a node on the flat store took.

On the node that serves snapshots, set these keys in section `[state-sync]` of file
`config/app.toml`:

- `snapshot-interval`: The default, 0, takes no snapshots. Use more blocks than pass
  during one snapshot. The node refuses snapshots together with
  `pruning = "everything"`.
- `snapshot-keep-recent`: The default is 2, and 0 keeps all snapshots.

The first usable snapshot is the one after block `U-1`. A node that joins also needs
the two headers after the snapshot.

On the new node, start from an empty data directory. Set these keys in section
`[statesync]` of file `config/config.toml`:

- `enable = true`.
- `rpc_servers`: At least two entries. Use two different servers.
- `trust_height` and `trust_hash`: A header at `U` or later that you have checked. It
  must be younger than `trust_period`, which is 168 hours by default.

Then start it with flag `--flat-store`. This flag accepts an empty data directory
only while `enable` is true. Like the switch, it works on localnet chains only.

If a restore is interrupted, start the node again. It discards the unfinished state
and begins from empty.

**Unverified:** In one localnet run with 8.1 million generated records, a snapshot
took 36 s and 428 MB. The new node needed 92 s, with the download from the same
machine, and at most 1.4 GB of disk space for its state. Nobody has measured this
with mainnet data or over a real network.

## Rollback

Command `nibid rollback` works on the flat store and undoes one block per run.
Stop the node first. If the command is interrupted, run it again before you start
the node.

It can go back to height `U-1`, but not below. Blocks through `U-1` were committed
on IAVL, and the command refuses a lower target without changing anything. It
also needs the target height in `flat.db`, so rollback to `U-1` ends when pruning
removes that height.

A rollback to `U-1` does not undo the switch. The next start runs block `U` on the
flat store again.

## When to Delete `application.db`

The node does not delete its old database. Stop the node and ask:

```sh
nibid check-old-app-db
```

Pass the same pruning flags and `--min-retain-blocks` as to `nibid start`, because
the command cannot see them. It only reads. The answers are:

- `NEEDED`: Only `application.db` has some heights that the pruning settings keep,
  or it is the source for a new `flat.db`. Keep it.
- `NEEDED FOR PROOFS ONLY`: `flat.db` has the state of all kept heights, but no
  proofs for some of them. Keep it if you serve proofs.
- `NOT NEEDED FOR QUERIES`: It can still replace a damaged `flat.db`, together
  with the blocks since the switch. You decide whether that is worth the space.
- `FREE TO REMOVE`: None of these applies.

With `pruning = "nothing"` the answer stays `NEEDED`. With `min-retain-blocks = 0`,
the default, the node keeps all blocks and does not reach `FREE TO REMOVE`.

A line `REMOVING IT LOSES heights A to B` names heights that only this database
has, whether or not the settings keep them. Remove flag `--flat-old-heights`
before you delete the database, because the node does not start without it.

After the deletion, the next start creates an empty `application.db`. It is not a
backup of anything. If `flat.db` is damaged after that, the node has to join again by
state sync.

### Replace a Damaged `flat.db`

This needs `application.db` at height `U-1` and all blocks since then. If the
chain was upgraded after the switch, start with the program from before the
upgrade.

1. Stop the node.
2. Rename `data/flat.db` to `data/flat-damaged.db`.
3. Start with `--flat-shadow --flat-switch-height U`, with the same `U` as before.
   The node imports the old state and replays the blocks. The advice in the node's
   error names a height too. Check that it is `U`.
4. Delete `data/flat-damaged.db` after the log says
   `the damaged flat store has been replaced`.

Without the old database or the blocks, the node has to
[join again by state sync](#add-a-node-after-the-switch).
Keep `data/priv_validator_state.json` in that case.
