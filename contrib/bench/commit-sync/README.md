# Commit Sync

What does a commit cost, how much of it is the disk, and what does
`FlatStore::with_background_sync` save? `run.py` explains how it measures.

- **rust, rust-background:** `nibiru-node-store`, synced and in the background.
- **go:** `store/flat/multi` on Pebble.
- **fsync:** 4 KiB overwritten in an allocated file, then `fdatasync`.
- **rust-tmpfs, go-tmpfs:** the same stores in memory, so without a disk.

The disk's share of a commit is the difference to the same store on tmpfs. That
includes writing and any reads, not only the sync.

Each sample starts new processes, so it first loads the database files into the
page cache. Without that, commits wait for reads of old values: with 1,000
changed keys the first ones took seconds. `report --cold` shows such samples.

`run.py restart` measures that case on copies of the stores: the first 20 blocks
after a start with nothing of the database in memory, once started plainly and
once after reading the database files from start to end.

## Run

```sh
cargo build --release -p nibiru-node-store --example commit_worker  # in node/
go build -tags flatbench,pebbledb -o goflat ./contrib/bench/commit-sync/goflat
python3 run.py sample --changes 55 --rust commit_worker --go goflat \
  --disk DIR --out samples.jsonl
python3 run.py report samples.jsonl
```

The Go worker needs `store/flat/multi` from `ud/rome-f4`. Build it in a tree that
has it. `DIR` must be on the disk to measure, and `/dev/shm` needs about 1 GB.
