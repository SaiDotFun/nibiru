# Memory Baseline

How fast could a Sai block be if the store cost nothing? This benchmark runs
the same blocks, from the same starting state, on:

- **iavl-pebble:** the store a node runs today.
- **flat-pebble:** `store/flat/multi`, one record per key and an LtHash.
- **memory:** `memstore`, ordered maps with no tree, hash, history or disk.
- **rust-memory:** the same Wasm calls from a Rust host, without cgo or Go.

All of them use Cranelift, with every contract pinned in memory.

## Workloads

- **w1:** one EndBlock that fills 128 orders over 48 markets.
- **w2:** one EndBlock with 128 closes.
- **w3:** w2 with a late Vault rejection, so the batch reruns order by order.
- **sends:** an ordinary block of 100 signed bank sends, through FinalizeBlock.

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
runs, because the timers add two clock reads to every crossing.

## Limits

- The Rust host replays recorded calls. Each starts from its own copy of the
  contract's state, and bank answers are recorded. So it has no shared state,
  no dispatch and no commit, and its total is a lower bound for a Rust node.
- For sweeps, Commit includes the application hash. For `sends`, the hash is
  computed in FinalizeBlock and is part of Block.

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

The test fails unless every store gives the same events, contract state and
balances as IAVL. The Rust host fails unless every response and gas number
equals Go's.
