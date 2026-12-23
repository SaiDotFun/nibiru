# Memory Baseline

How fast could a Sai block be if the store cost nothing? This benchmark runs
the same blocks, from the same starting state, on:

- **iavl-pebble:** the store a node runs today.
- **iavl-memory:** the same tree and hashes on an in-memory database.
- **flat-pebble:** `store/flat/multi`, one record per key and an LtHash.
- **memory:** `memstore`, ordered maps with no tree, hash, history or disk.
- **rust-memory:** the same Wasm calls from a Rust host, without cgo or Go.

All of them use Cranelift, with every contract pinned in memory.

## Workloads

- **w1:** one EndBlock that fills 128 orders over 48 markets.
- **w2:** one EndBlock with 128 closes.
- **w3:** w2 with a late Vault rejection, so the batch reruns order by order.
- **sends:** an ordinary block of 100 signed bank sends, through FinalizeBlock. No
  order triggers, but the EndBlock hooks still look for one.

## Parts

The parts of a sweep add up to its block time:

- **Contract:** compiled contract code, the VM around it, and the crossings
  between the VM and its host.
- **JSON:** encoding messages for the VM and decoding its responses.
- **Get, Write, Iterate:** store callbacks, including gas metering and the
  cache layers above the store.
- **Query, API:** queries to other modules and address conversion.
- **Outside:** everything that is not a VM call, such as message dispatch.

Block and Commit come from runs without part timers. Parts come from separate
runs, because the timers add two clock reads to every crossing. CPU counts every
thread, so on Go it includes garbage collection. It is steadier than wall time
on a busy machine.

## Steps

Each difference between two rows says what one change removes, for Block and
Commit together:

- **Disk:** iavl-pebble minus iavl-memory.
- **Tree and hashing:** iavl-memory minus memory.
- **Go around the Wasm calls:** memory minus rust-memory. This is cgo, JSON
  handling, message dispatch, events, and the store layers above the maps.

The differences are taken within a round, where the runs are seconds apart.
Every round runs each store once, and the next round reverses the order.

## Limits

- **The Rust host is a lower bound, not a Rust node.** It only replays recorded
  VM calls. Each call starts from its own copy of the contract's state, and bank
  answers are recorded. It does no message dispatch, keeps no shared state and
  commits nothing. A real node adds all of that.
- Contract time is not pure compute. It includes the VM runtime, and on Go the
  cgo crossings.
- iavl-memory runs on MemDB, whose iterators are slower than Pebble's. That
  moves some time from Disk to Tree and hashing. Compare the Iterate parts.
- Every sample opens a new copy of the database, so its caches start cold. A
  node that has been running reads less from disk. This raises Get, Iterate and
  Commit on both Pebble rows.
- Rows from one run can be compared. The contracts are not byte-identical to
  those of earlier reports, so do not compare milliseconds across reports.
- For sweeps, Commit includes the application hash. For `sends`, FinalizeBlock
  computes the hash, so it is part of Block.

## Run

```sh
python3 overlay.py test -c -o keeper.test
cargo build --release --manifest-path rust-host/Cargo.toml
cargo build --release --features cranelift \
  --manifest-path ../../../lib/wasmvm/libwasmvm/Cargo.toml
python3 run.py --binary keeper.test --rust-host rust-host/target/release/rust-host \
  --lib DIR_WITH_LIBWASMVM --contracts DIR_WITH_SAI_WASM --out results
```

`DIR_WITH_SAI_WASM` needs perp, oracle, vault, vault_token_minter and sai_pulse,
built from sai-perps `db69e8b36` with
`x/wasm/keeper/wasmbench/e7-perp-48.patch` applied.

In a sweep, the test fails unless every store gives IAVL's events, Perp and Vault
state, and trader balance. The first run of each store scans the whole state of
both contracts, and later runs read the known keys. For `sends` it compares the
FinalizeBlock response: results, gas, events and updates, but not the state. The
Rust host fails unless every response and gas number equals Go's.
