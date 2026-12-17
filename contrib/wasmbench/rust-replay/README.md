# Pure-Rust Wasm Replay

Experiment E5 compares the Go host's VM wall time with a Rust host
running the same Wasm entry points. The difference is an upper bound on
what a Rust host removes. It includes replacing the Go store and keeper
query path and skipping Go response decoding.

## Build and Run

Build from the repository root on Homebox with Rust 1.95.0, the toolchain
used for the shipped libwasmvm.

```sh
taskset -c 8-15 cargo +1.95.0 build --release --locked -j6 \
  --manifest-path contrib/wasmbench/rust-replay/Cargo.toml
```

The binary uses Singlepass, a 32 MiB instance memory limit, and the 100
MiB module cache. The release profile matches libwasmvm, including
`lto = false`, 16 codegen units, and overflow checks. The Rust binary
links the VM directly and uses the local system linker. The shipped Go
host calls a CI-built shared library through cgo.

For E6, put the knob contract in a directory named by its checksum as
`<sha256>.wasm`, then pass a trace in the format described in
[TRACE.md](../TRACE.md). Use a cache directory owned by this run.

```sh
contrib/wasmbench/rust-replay/target/release/rust-replay \
  /absolute/path/trace.jsonl /absolute/path/wasm /absolute/path/cache
```

The command compares raw response bytes in both storage modes and
compares VM gas in fair mode. Fair mode charges the Go SDK's store gas,
including the contract's namespace prefix and iterator seek costs.
Bare mode omits store gas charges and retains address and query gas.
The command prints every mismatch it reaches and exits nonzero if either
mode fails.

## W1 on Homebox

Build the Go test binary with tags `wasmbench,pebbledb`. Set
`SAI_SWEEP_ARTIFACTS` to the 48-market artifacts and `WASM_REPLAY_W1` to
the trace directory. Run `keeper.test -test.run '^TestWasmReplayW1$' -test.v`
and save its output. The test compares the ordered event hash and all
three state hashes before writing the trace.

Run `measure.py` under
`flock /tmp/boundary-bench-timing.lock taskset -c 0,2,4,6 env GOMAXPROCS=4`.
The script takes the two binaries, trace and cache directories, Go gate
log, loaded libwasmvm file, and the Nibiru and Perp commit IDs. It rotates
the three arms through five warm-ups and 30 recorded sweeps. Each sample
uses exclusive VM times per entry point. A parent timer subtracts the
inclusive time of its direct children, so nested queries count once.
