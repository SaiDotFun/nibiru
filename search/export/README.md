# Filling the Search Index From a Stopped Node

Program `search/export` reads a node's databases directly. Use it to fill the
index of service `nibiru-search` with a long history, instead of reading each
block over RPC.

## What It Reads

It opens two directories under the node's `data` directory:

- `blockstore.db`: headers and transactions
- `state.db`: execution results and events

It needs no other database. Both open in read-only mode, and in the localnet run
below the files had the same hashes before and after. Two limits follow from how
the databases take their lock:

- **The node must be stopped.** Read a copy, not a node's own directory. The
  exporter refuses a directory that a running process holds. Make the copy while
  the node is stopped, or from one disk snapshot that holds both databases. Do
  not run `cp` or `rsync` on a running node: the files change during the copy.
- **Pebble needs write permission.** It creates its `LOCK` file even in read-only
  mode, so a read-only mount or a user without write access fails with
  `permission denied`. Mount a snapshot as a writable clone.

The node must have kept its execution results (`discard_abci_responses = false`).
A pruned node has only its last blocks. The import starts at the lowest height in
`blockstore.db`.

## Build

From the repository root:

```sh
go build -tags pebbledb -o search-export ./search/export
cd search
cargo build --release -p nibiru-search
cargo build --release -p nibiru-search-backfill --examples
```

Put `search-export`, `target/release/nibiru-search` and the two programs in
`target/release/examples` on your `PATH`. Take all four from one commit, so that they
agree on the format of the index. `-tags pebbledb` is required for a node with `db_backend = "pebbledb"`.

## Steps

The examples use these names:

```sh
COPY=/data/node-copy/data        # holds blockstore.db and state.db
INDEX=/data/search-index         # a new directory
NODE=http://127.0.0.1:26657      # a running node of the same chain
ARCHIVE=https://rpc.archive.nibiru.fi
EXPORT="search-export -backend pebbledb -data $COPY"
```

The commands below are for `bash`, which splits `$EXPORT` into words.

1. **Compare a sample with a running node.** Choose ranges from old and recent
   history that the node still serves. Command `export_check` compares every field
   of every block, and reads each block over RPC. Keep the ranges small.

   ```sh
   export_check $ARCHIVE 5000000 5000999 $EXPORT
   export_check $ARCHIVE 52000000 52000999 $EXPORT
   ```

   Go on only if each run ends with `no difference`.

2. **Import.** The first number is how many of the newest heights to load. A
   number above the chain's height loads everything. Keep the batch at 1024.

   ```sh
   export_import 1000000000 1024 $INDEX $EXPORT
   ```

   The command prints its position every minute and a total at the end. It stops
   on the first error. For each block, the exporter checks the results against the
   hash in the next header, and the store checks the link to the neighboring block.

3. **Start the service** on the same index, after the import has exited. Only one
   process can open the index.

   ```sh
   nibiru-search --db $INDEX --chain-id cataclysm-1 --node $NODE --archive $ARCHIVE
   ```

   The service follows new blocks at once. It reads the blocks between the end of
   the copy and the start of the service from `--archive`, at 50 blocks per second
   unless `--blocks-per-second` says otherwise. It also builds the second index,
   for Ethereum logs, from the first.

4. **Wait for full coverage.**

   ```sh
   curl -s http://127.0.0.1:26659/coverage
   ```

   The index is complete when `coverage` and `evm_coverage` each list one range,
   from the first height to the newest. Until then, a search over missing heights
   returns an error, not a partial result. Send clients to the service after that.

## After an Interruption

Run the same command again. A batch is written completely or not at all, so there
is nothing to clean up.

- **Import:** batches that are already in the index are skipped.
- **Service:** it continues from the heights that are indexed.
- **Disk full:** free some space, then run the command again.
- **An error that names a height:** do not delete the index. `the chain committed`
  means that the copy has other results than the chain at that height. `no block`
  or a missing result means that the copy is incomplete. Both need another copy.
  `conflicting block` means that the copy and the index disagree. Compare that
  height with a node before going on.

## Disk Space

For mainnet, with sizes in GiB:

| Item | Size | Basis |
| --- | ---: | --- |
| `blockstore.db` | 911 | Measured on the public archive, December 2026 |
| `state.db` | 217 | Measured on the same node |
| Search index | 121 | Estimate from samples of real blocks in five eras |
| Ethereum index | 5 | Estimate from 86 bytes per recent block |

A full copy next to the index needs about 1,250 GiB. Compaction also needs free
space while the import runs. That amount has not been measured, so plan for as
much again as the index: about 1,400 GiB in total. With a writable clone of a disk
snapshot, only the index needs new space: about 250 GiB.

## What Is Measured

Measured:

- **Localnet:** 1,271 blocks from a real node store, with 831 transactions and
  18,955 events. Every block was equal to the same block over RPC. The fill took
  0.2 seconds, which is too short to predict a long run.
- **Generated blocks:** 20,000 blocks of about 7.5 KB took 10 to 13 seconds. That
  is 1,585 to 1,945 blocks per second on two cores of a busy machine, with the
  files already in memory.

Estimated, for 52.5 million mainnet blocks:

- **8 to 28 hours.** The lower figure assumes the same number of blocks per second.
  The higher one assumes the same number of bytes per second, because mainnet
  blocks take about 23 KB in the two databases, three times the generated ones.
- A disk that delivers less than about 45 MB/s of these reads makes even the
  higher speed impossible.

Not tested: a mainnet store, a store of this size, and a real store with results
in the format of older releases. Generated blocks cover the older format.
