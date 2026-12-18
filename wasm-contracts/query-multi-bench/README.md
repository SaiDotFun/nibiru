# Measure query_multi on the Go node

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
