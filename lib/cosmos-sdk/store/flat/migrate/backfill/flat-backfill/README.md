# flat-backfill

`flat-import` creates `flat.db` from a node's `application.db` at one height. A
query below that height fails, because `flat.db` has no history there.
`flat-backfill` adds the missing history from the versions that
`application.db` still holds. It works downward from the import height, so
recent heights become readable first.

You need it only for queries at heights below the import. A node commits blocks
without it.

## Before You Start

- Stop the node. Both commands need `application.db` for themselves and fail to
  open it while a node is running. `flat-backfill` also needs `flat.db`.
- Keep `application.db` until the backfill is done. It is opened read-only.
- Set the node's pruning to `nothing`, or to a window that covers the heights
  you want. The node's next pruning pass deletes backfilled heights outside its
  window, and a later backfill does not bring them back.
- Check the free disk space against [Disk](#disk).

## Run It

From the repository root, with the node's data directory as source:

```sh
go build -tags pebbledb -o build/ \
  ./lib/cosmos-sdk/store/flat/migrate/live/flat-import \
  ./lib/cosmos-sdk/store/flat/migrate/backfill/flat-backfill

build/flat-import   -source ~/.nibid/data -dest ~/.nibid/data
build/flat-backfill -source ~/.nibid/data -dest ~/.nibid/data
```

Skip `flat-import` if `flat.db` exists already. The backfill can also run after
the node has committed blocks to `flat.db`. Stop the node for it.

If `application.db` is a GoLevelDB database, add `-backend goleveldb` to both
commands.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-workers` | 4 | Groups of 64 heights to convert at once |
| `-cache-mib` | 1024 | Block cache for each of the two databases |
| `-max-io` | no limit | Source reads plus records written per second |

Use `-max-io` if other programs need the disk.

## Stop and Resume

Press Ctrl-C or send SIGTERM. The command prints the oldest height it reached,
then `context canceled`, and exits with code 1. Run the same command again to
continue from there. The flags may differ.

Killing the process or losing power is safe too. The next run repeats the
heights that were not yet complete, at most 64 for each worker. In between, the
node can run, and every completed height can be queried.

## Check the Result

1. The exit code is 0 and the last line names the oldest height that queries
   can read:

   ```
   oldest height 1: 168282 records from 425334 source reads in 8.6s
   ```

   If the source was pruned, one more line follows, starting with `the source
   has no older history`. The exit code is still 0, and the heights down to the
   printed one are complete.
2. Run the command again. It must print `0 records`. With a pruned source it
   prints the `no older history` line again.
3. Start the node and send a query at an old height, for example
   `nibid query bank balances ADDRESS --height HEIGHT`. Compare the answer with
   a node that still runs on `application.db`.

The command checks every IAVL node it reads against its hash, starting from the
stored commit of each height. On a mismatch it stops with an error.

## Time

All runs were on a 12-core machine with a load average between 20 and 30, so a
quiet machine should be faster.

| Source | Records written | Reads per record | Time | Per million records |
| --- | --- | --- | --- | --- |
| Test node, 28 stores, 718 heights, 31,391 live records, 4 workers | 168,282 | 2.5 | 8.6 s | 51 s |
| One Wasm store with 2.98 million live records from mainnet, 1,000 generated blocks, 1 worker | 48,436 | 26 | 30 s | 620 s |
| The same store, 563 MB of it read from disk, 1 worker, stopped after 20 s | 23,324 | 27 | 20 s | 858 s |

The number of reads per record makes the difference. It grows with the size of
the store. A record is one key that one block changed.

In the first two runs the source files were in memory. In the second case 4
workers took 35 s, no faster than one. A later run of that case took over 3
minutes, and we did not find out why. Three more runs on the same files were
not that slow. The backfill of a full mainnet archive has not been measured, nor
has a source larger than memory.

## Disk

`application.db` and `flat.db` exist side by side until the backfill is done.
Measured on the test node from the first row above:

| Moment | Size |
| --- | --- |
| `application.db`, unchanged by both commands | 60 MB |
| `flat.db` after `flat-import` | 14 MB |
| `flat.db` during `flat-backfill`, largest of 37 samples | 26 MB |
| `flat.db` after `flat-backfill` | 22 MB |
| `flat.db` after it was opened and closed once more | 4.5 MB |

Do not scale these numbers up to a large archive. At this size, temporary files
are most of `flat.db`. After compaction, history took 18 bytes per record on the
test node and 88 bytes on the Wasm store from the second row under Time.

On a large archive, backfill part of the history first. Stop the command after a
while, note the oldest height it printed, and compare the growth of `flat.db`
with the heights still to go.

Each backfilled height also stores its commit record, about 630 bytes after
compression with 28 stores, even if the block changed nothing.
