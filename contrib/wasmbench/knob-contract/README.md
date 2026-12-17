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
  -w /code -e CARGO_TARGET_DIR=/target -e CARGO_BUILD_JOBS=4 \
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

## Quiet-Window Rerun

Use the prebuilt Go keeper test, Go trace recorder, E5 Rust replay binary,
Wasm artifacts, and shipped libwasmvm on Homebox. The command waits for
one-minute load below 2 before each timed arm, up to ten minutes per arm.
A timeout marks the entire run provisional. It preserves the raw input
and trace files under the lane directory and replaces the output only
after both grids pass.

```sh
python3 /w/ud/wbb/l6/nibiru/contrib/wasmbench/knob-contract/rerun.py \
  --out /w/ud/wbb/l6/e6-density.jsonl \
  --go-commit 6d119a204c2911c96dbbe901a807ecea46116cbe \
  --replay-commit 8a6be9a0b64af5b1f4714de0b6befc9e76d03618
```

The grid seeds 10,000 keys per contract and uses five warm-ups and 30
measured rounds. The Go runner reverses case order in alternate rounds.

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
`db_next_key`. Both variants consume the same keys. The marginal savings
subtract each variant's median zero-step call cost before comparing the
cost per step.

The existence knob uses `Path::has`, which reads the full value through
`db_read`. The analysis reports read value-size sensitivity against a
fixture with 1-byte values at the same key count. Treat the positive
difference as a generous ceiling on potential `db_has` copying savings.
The comparison also changes backend work and stored values, and the Go
cache store implements `Has` through `Get`.

The batch-eight estimate takes the full-value scan's marginal cost per
step and multiplies it by the number of callbacks a batch would eliminate.
This is an ideal ceiling because the batch still advances the iterator
and delivers its data.

```sh
python3 contrib/wasmbench/knob-contract/summarize.py /w/ud/wbb/l6/e6-density.jsonl
```

## Prepare the Go Runner and Replay Recorder

Build `keeper.test` from the source commit passed to `--go-commit`. Build
`replay.test` from the reviewed E6 source with three recorder files from
the pinned E5 source revision.
Copy them into the lane's Homebox source copy before building the recorder.

```sh
git archive 8a6be9a0b64af5b1f4714de0b6befc9e76d03618 \
  lib/wasmvm/bench_raw.go \
  x/wasm/keeper/wasmbench/trace.go \
  x/wasm/keeper/wasm_replay_test.go |
  ssh homebox tar -x -C /w/ud/wbb/l6/nibiru
```

From the Nibiru root on Homebox, compile each runner. Build or copy
`/w/ud/wbb/l6/rust-replay` from the E5 revision passed to `--replay-commit`.

```sh
taskset -c 8-15 env GOFLAGS=-p=4 go test -c -tags wasmbench,pebbledb \
  ./x/wasm/keeper -o /w/ud/wbb/l6/keeper.test
taskset -c 8-15 env GOFLAGS=-p=4 go test -c -tags wasmbench,pebbledb,knob_replay \
  ./x/wasm/keeper -o /w/ud/wbb/l6/replay.test
```

The recorder checks the artifact, operation counts, compute checksum, and
SDK gas against the Go run. Its manifest binds each Go record's SHA-256
to its trace's SHA-256. Replay checks the entire manifest and trace set
before recording samples.

The fair Rust storage mode checks raw VM response bytes and both VM gas
counters. The Rust binary uses the in-tree Wasmer Singlepass revision,
which differs from the compiler in the shipped libwasmvm loaded by Go.
Go measures the keeper sudo call. Rust measures the VM span over E5's
B-tree storage. The records carry both differences in `comparison_caveats`.
