# Module Read Fixture

The app test deploys this contract without an X-contract role. The mixed
query reads five record types from three stores. The sizes query forces
a continuation without copying the large values back into JSON. The
balance query checks chunking and measures the complete smart query.

## Rebuild

Run from the repository root with Rust 1.95.0 and the
`wasm32-unknown-unknown` target. The standard library can emit memory
copy and sign extension instructions that the VM rejects. Lower both
before checking the artifact into the test directory.

```bash
export CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-$PWD/target}"
RUSTFLAGS='-C link-arg=-s -C target-cpu=mvp' cargo build --locked \
  --target wasm32-unknown-unknown --release -p ext-raw-fixture
bun x --bun --package binaryen@123.0.0 wasm-opt \
  "$CARGO_TARGET_DIR/wasm32-unknown-unknown/release/ext_raw_fixture.wasm" \
  -o app/testdata/ext_raw_fixture.wasm -Os --enable-bulk-memory \
  --enable-sign-ext --llvm-memory-copy-fill-lowering --signext-lowering
just wasmvm build-rust --features cranelift
go test -tags wasmvm_cranelift ./app -run TestModuleKVContract \
  -bench BenchmarkModuleKVContract -benchmem
```

## Using the Reader

Enable feature `ext-raw` on `nibiru-std`. The request type determines
the output type. The following call returns one vector of amounts and
one vector of validator records. Each vector preserves input order.

```rust
let (amounts, validators) = deps.querier.query_ext_raw((
    BankBalances::new(&accounts, "unibi"),
    StakingValidators::new(&operators),
))?;
```

Match each typed result against `RawRead::Value`, `RawRead::Missing`, or
`RawRead::DecodeError`. For raw bytes, use `ExtKey::new(module, key)`
or `ExtKeys::new(module, keys)`. A present empty value differs from
an absent key. A failed host call aborts the whole request.

The host exposes the current transaction view of the bank, staking, and
slashing stores. The caller depends on the underlying storage format.
Coordinate decoder updates with module migrations. Stored balances may
include locked funds. Delegation shares use SDK decimal atomics and
require the validator exchange rate to calculate tokens.

## Binary Interface

The VM import `env.module_kv_read` accepts and returns region pointers.
A null result indicates a rejected request. Gas exhaustion traps. All
integers in the buffers use big-endian byte order.

```text
request    version=1:u8  group+
group      module:u8  count:u16  (length:u16 key:bytes) * count
response   version=1:u8  more:u8  count:u16  entry * count
entry      status:u8  length:u32  value:bytes
```

Module IDs 1, 2, and 3 select bank, staking, and slashing. Entry status
0 carries a value. Status 1 denotes a missing key with zero length.
The library splits requests at 2,048 keys or 64 KiB. The host sets
`more=1` if the next result would exceed 1 MiB. The library resubmits
the unreturned suffix. Both attempts to fetch the boundary record
consume gas. A single record too large to return fails the call.
