# E6 Knob Contract

The contract seeds raw storage values with fixed byte lengths. Its sudo and
execute entry points accept the same knobs. The Go runner checks the counts,
compute checksum, and SDK gas of every sample. Each call receives a fresh
cache over the fixture, and the runner discards that cache. Its timer covers
the keeper sudo call, including VM execution and storage callbacks.

## Build the Two Artifacts

Run on Homebox. This is the same pinned AMD64 optimizer image, release
build, strip flag, and Binaryen pass used for the Sai Perps sweep.

```sh
mkdir -p /w/ud/wbb/l6/artifacts
taskset -c 8-15 podman run --rm --entrypoint /bin/sh \
  -v /w/ud/wbb/l6/nibiru/contrib/wasmbench/knob-contract:/code:ro \
  -v /w/ud/wbb/l6/artifacts:/out \
  -v wbb-l6-target:/target \
  -v wbb-l6-registry:/usr/local/cargo/registry \
  -w /code -e CARGO_TARGET_DIR=/target -e CARGO_BUILD_JOBS=6 \
  -e 'RUSTFLAGS=-C link-arg=-s' \
  docker.io/cosmwasm/optimizer:0.17.0@sha256:7e0b9229c1a4118d0c9a2af2e7f5d95a91f264c26a2ce5681c779926e74d7f85 \
  -ec '
    cargo build --locked --release --target wasm32-unknown-unknown
    wasm-opt -Os /target/wasm32-unknown-unknown/release/knob_contract.wasm -o /out/knob.wasm
    cargo build --locked --release --target wasm32-unknown-unknown --features key-only
    wasm-opt -Os /target/wasm32-unknown-unknown/release/knob_contract.wasm -o /out/knob-key-only.wasm
    sha256sum /out/*.wasm
  '
```

## Run the Go Grid

Compile from the Nibiru root on Homebox, then run from the lane directory.

```sh
taskset -c 8-15 env GOFLAGS=-p=6 go test -c -tags wasmbench,pebbledb ./x/wasm/keeper -o /w/ud/wbb/l6/keeper.test

flock /tmp/boundary-bench-timing.lock taskset -c 0,2,4,6 env GOMAXPROCS=4 \
  WBB_KNOB_ARTIFACTS=/w/ud/wbb/l6/artifacts \
  WBB_KNOB_LIB=/w/ud/wbb/l6/nibiru/lib/wasmvm/internal/api/libwasmvm.x86_64.so \
  WBB_KNOB_COMMIT=REPLACE_WITH_FULL_SOURCE_SHA \
  WBB_KNOB_JSONL=/w/ud/wbb/l6/e6-density.jsonl \
  /w/ud/wbb/l6/keeper.test -test.run '^TestKnobDensity$' -test.v
```

Omit `WBB_KNOB_JSONL` to run the count and rollback checks with eight
seeded keys. The grid defaults to Pebble. Set `WBB_KNOB_STORE=memory`
for the in-memory mode. The grid seeds 10,000 keys per contract and uses five warm-ups
and 30 measured rounds. The runner reverses case order in alternate rounds.

## Read the Results

The density grid varies successful point reads and compute iterations at 32,
1,024, and 16,384 bytes per value. It uses the other knobs in the count checks,
the existence comparison, and the scan comparison. Compute time comes from the
median no-read call at each compute target minus the median no-op call.
At each cell, divide the read count by that compute time in milliseconds.
The storage share is the median paired increase over the no-read call divided
by the cell's median wall time. Thresholds interpolate between adjacent
measured densities. Each successful read counts as one storage callback
round trip.

The storage share includes the Go store, callback, VM import, and Wasm
read-loop work. A separate measurement is needed to attribute the increase
to the boundary bucket B3 alone.

The feature flag `key-only` changes range steps from `db_next` to
`db_next_key`. Both variants consume the same keys. The `db_has` estimate
compares successful existence checks on full-sized values with reads of
1-byte values at the same key count. This measures a proxy for avoiding
value transfer on a hit. The batch-eight estimate subtracts the median zero-step
range cost from the median scan cost, divides by the number of steps, and
multiplies by the number of callbacks batch-eight would eliminate. Treat this as an ideal ceiling for
the estimate. A batch must still advance the iterator and deliver its data.

```sh
python3 contrib/wasmbench/knob-contract/summarize.py /w/ud/wbb/l6/e6-density.jsonl
```

## Replay the Same Cells in Rust

Build or copy the E5 `rust-replay` binary from branch `ud/bb-l5`. Its
recorder is a separate dependency while the lane PRs are open. Copy the
three recorder files from the corresponding E5 commit into the Homebox
source copy for this lane.

```sh
git archive origin/ud/bb-l5 \
  lib/wasmvm/bench_raw.go \
  x/wasm/keeper/wasmbench/trace.go \
  x/wasm/keeper/wasm_replay_test.go |
  ssh homebox tar -x -C /w/ud/wbb/l6/nibiru
```

From the Nibiru root on Homebox, build the optional recorder and capture
one committed-state trace per Go record. The test checks the artifact,
operation counts, compute checksum, and SDK gas against the Go run. Trace
capture runs on build cores and writes the raw fixture data to the lane
directory.

```sh
taskset -c 8-15 env GOFLAGS=-p=6 go test -c -tags wasmbench,pebbledb,knob_replay \
  ./x/wasm/keeper -o /w/ud/wbb/l6/replay.test

taskset -c 8-15 env GOMAXPROCS=6 \
  WBB_KNOB_ARTIFACTS=/w/ud/wbb/l6/artifacts \
  WBB_KNOB_REPLAY_INPUT=/w/ud/wbb/l6/e6-density.jsonl \
  WBB_KNOB_REPLAY_DIR=/w/ud/wbb/l6/traces \
  /w/ud/wbb/l6/replay.test -test.run '^TestKnobDensity$' -test.v

flock /tmp/boundary-bench-timing.lock taskset -c 0,2,4,6 env GOMAXPROCS=4 \
  python3 contrib/wasmbench/knob-contract/rust_grid.py \
  /w/ud/wbb/l6/e6-density.jsonl /w/ud/wbb/l6/traces /w/ud/wbb/l6/rust-replay \
  /w/ud/wbb/l6/rust-cache REPLACE_WITH_E5_SOURCE_SHA \
  > /w/ud/wbb/l6/e6-rust.jsonl
```

The fair Rust storage mode checks raw VM response bytes and both VM gas
counters on each run. It uses the E5 B-tree backend and records VM wall
time. Go records cover the keeper call, and the runs acquire the timing
lock separately. The two series compare the same cells with different
host storage and timer scopes.
