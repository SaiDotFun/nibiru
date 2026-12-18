# Measure query_multi on the Go node

This experimental branch requires a rebuilt Cranelift library and matching
Go bindings. The fixture imports `env.module_kv_read` even when running a
control mode. The original VM cannot instantiate it.

Run from the repo root. The test deploys the fixture in memory, pins its
code and checks every ordered result against the bank keeper. The raw
single-query and typed balance handlers exist only in the test binary.

```sh
export CARGO_TARGET_DIR="$(mktemp -d)"
RUSTFLAGS='-C target-cpu=mvp' cargo build --locked --release \
  --target wasm32-unknown-unknown -p query-multi-bench
export QUERY_MULTI_WASM="$CARGO_TARGET_DIR/fixture.wasm"
bun x --bun --package binaryen@123.0.0 wasm-opt \
  "$CARGO_TARGET_DIR/wasm32-unknown-unknown/release/query_multi_bench.wasm" \
  -o "$QUERY_MULTI_WASM" -Os --llvm-memory-copy-fill-lowering \
  --signext-lowering --mvp-features
go test -c -o "$CARGO_TARGET_DIR/replay" ./x/wasm/keeper
GOMAXPROCS=1 QUERY_MULTI_ROUNDS=30 taskset -c 7 "$CARGO_TARGET_DIR/replay" \
  -test.run '^TestQueryMultiReplay$' -test.timeout 30m > replay.log
```

Choose an available CPU. To switch VM compilers on Linux, set
`LD_LIBRARY_PATH` to the directory with the matching libwasmvm and verify
the resolved path with `ldd`. Run again with `QUERY_MULTI_ALLOC=1` to
sample process-wide Go heap allocation deltas separately from timing.

Each JSON line reports one call after warmup. Group by Workload, Count
and Mode. NS is wall time including the outer QuerySmart and contract
response encoding. The Go baseline returns strings directly. Validation,
setup, request preparation in Go and commit are outside the timer.
The test uses an infinite outer SDK meter to measure large workloads.
Production query budgets may stop them earlier.

Distinct uses funded addresses. Repeat reads the first address repeatedly.
Mixed alternates Balance and SupplyOf starting with Balance. Partial uses
an invalid address every 16 slots starting at zero. Each round shuffles
the modes with a reproducible seed.

| Mode | What runs |
| --- | --- |
| go | Native bank keeper loop with address parsing |
| bank | CosmWasm bank query per item |
| stargate | Stargate query per item with JSON response |
| raw | Custom query per item with protobuf response |
| multi | Generic query_multi with protobuf results |
| typed | Balance-only batch with direct keeper reads and a shared denomination |

Both batch modes split the workload into groups of at most 256.
Typed skips mixed workloads. Its direct reads bypass per-item query
routing and child store construction. The raw comparison also changes
the request wrapper and guest decoder, so its difference from Stargate
includes more than JSON conversion.


## Experimental Module Reads

- `kv_one`, `kv_batch`, and `kv_wide` accept one Bech32 address per balance.
  They send up to 1, 256, and 2,048 keys per callback, respectively. An invalid
  address yields an error slot without a lookup. A missing balance yields zero.
  The guest parses current unsigned decimal values and legacy protobuf coins.
- `bytes_one`, `bytes_batch`, and `bytes_wide` accept prebuilt keys in the
  addresses field and return stored values. The outer JSON uses base64 for
  both. A missing key yields an empty string. These timings include base64
  conversion in the guest.
- `bytes_echo` decodes the keys and computes fixture balances from the account
  numbers without reading storage. It returns identical bytes. Its timing
  includes synthesizing values and cannot isolate FFI time by subtraction.

Every raw request starts with module byte 1 for bank. Each key ends with
its four-byte big-endian length. Each response section contains one status
byte and the stored bytes, followed by the length including the status.
Status 0 means present, 1 missing, and 2 denied. The contract emits an
error slot for denied reads and rejects malformed responses.

The benchmark uses 20-byte addresses and denomination `unibi`. A 2,048-key
request occupies 63,489 bytes. Larger keys may exceed the 64 KiB host limit
at the same width. The fixture fixes the width to compare call counts.

## Reproduce the Raw KV Comparison

Use an isolated checkout on Linux ARM64. This experimental VM adds a
callback to the Go/Rust interface. The version check rejects the bundled
library. Keep the rebuilt library local to the replay process.

Before the fixture build above, run the following commands from the root.

```sh
export out="$(mktemp -d)"
mkdir "$out/lib"
(
  cd lib/wasmvm/libwasmvm
  CARGO_TARGET_DIR="$out/vm" cargo build --release --locked --features cosmwasm-vm/cranelift
  cmp bindings.h ../internal/api/bindings.h
  cp "$out/vm/release/libwasmvm.so" "$out/lib/libwasmvm.aarch64.so"
)
export LD_LIBRARY_PATH="$out/lib"
```

After building the optimized guest and setting QUERY_MULTI_WASM, run the
following commands. The overlay restricts shared Multicall execution to
the Balance method. Run other query tests without the overlay.

```sh
python3 wasm-contracts/query-multi-bench/overlay.py "$out/timed"
python3 wasm-contracts/query-multi-bench/overlay.py "$out/diag" --diag
go test -overlay "$out/timed/overlay.json" -c -o "$out/timed.test" ./x/wasm/keeper
go test -overlay "$out/diag/overlay.json" -c -o "$out/diag.test" ./x/wasm/keeper
ldd "$out/timed.test" | grep libwasmvm
export GOMAXPROCS=1
unset QUERY_MULTI_ALLOC
"$out/timed.test" -test.run '^Test(BenchKVRead|RawContract)$'
QUERY_MULTI_ROUNDS=50 taskset -c 7 "$out/timed.test" \
  -test.run '^TestRawReplay$' -test.timeout 30m > "$out/cranelift.time"
QUERY_MULTI_ROUNDS=5 taskset -c 7 "$out/diag.test" \
  -test.run '^TestRawReplay$' -test.timeout 30m > "$out/cranelift.diag"
gzip -n "$out/cranelift.time" "$out/cranelift.diag"
```

The diagnostic overlay counts callbacks, temporary query contexts, reads
and bytes in a single serial test. It also collects Go heap and raw handler
timing samples. Only the timed binary supplies latency measurements.
The host grants access in the keeper test binary alone. The wire charge
of one SDK gas per byte plus one per call is experimental.
