# Pure-Rust Wasm Replay

Experiment E5 compares the Go host's VM wall time with a Rust host
running the same Wasm entry points. The difference bounds the time a
Rust host could remove across the VM binding, store, and query path.

## Build on Homebox

Sync one clean, committed checkout to Homebox. Build the Go test binary,
Rust replay, and matched shared library together. Pass the full Git SHA
of the checkout that was synced.

```sh
python3 contrib/wasmbench/rust-replay/build.py \
  --out-dir /w/ud/wbb/l5/review2/build \
  --target-dir /w/ud/wbb/l5/nibiru/contrib/wasmbench/rust-replay/target \
  --nibiru-commit NIBIRU_REVISION
```

The build uses Rust 1.95.0, the locked release profiles, and four build
jobs. Both Rust artifacts use Singlepass, the same Wasmer source, 16
codegen units, and overflow checks. The Go arms use a shared library.
The Rust replay links the VM directly. The builder writes `build.json`
after staging the prebuilt artifacts and their digests. The shipped
library stays at its original path.

## Rerun W1

Run `measure.py` with the prebuilt binaries and libraries. Pass the matching
build's Git revision and the 48-market Perp artifact revision.

```sh
python3 contrib/wasmbench/rust-replay/measure.py \
  --binary /w/ud/wbb/l5/review2/build/keeper.test \
  --rust-replay /w/ud/wbb/l5/review2/build/rust-replay \
  --matched-lib /w/ud/wbb/l5/review2/build/lib/libwasmvm.x86_64.so \
  --build-metadata /w/ud/wbb/l5/review2/build/build.json \
  --shipped-lib /w/ud/wbb/l5/nibiru/lib/wasmvm/internal/api/libwasmvm.x86_64.so \
  --work-dir /w/ud/wbb/l5/review2/run \
  --artifacts /w/ud/sai-sweep-bench/index/wasm-wide \
  --nibiru-commit NIBIRU_REVISION \
  --sai-perps-commit db69e8b36dd7c72f372eb2874150b124079eb9d9 \
  --out /w/ud/wbb/l5/e5-rust-replay.jsonl
```

The driver holds the timing lock, runs the Go and Rust correctness gates,
then waits up to ten minutes for one-minute load under 2. It runs five
warm-ups and records 30 samples for each arm. Pass `--provisional` for a
development run. A load timeout also sets that flag in the output. The
driver rewrites the result only after all four arms pass.

The Go gate provides the trace digest and correctness hashes. Timed Go
runs verify the same ordered entry points, module checksums, and parent
calls. Each Go process reports the hash of the library it actually mapped.
The shipped-library rows give a separate reference. The driver checks
the build manifest's revision, profile, and artifact digests before the
gate. Both executable digests appear in every record. Only Go rows
carry a mapped library digest. The Go gate, matched Go worker, and
shipped Go worker each write their own Wasm cache under `--work-dir`.

Raw VM time uses the exact recorded argument bytes and covers instance
creation, execution, gas reporting, and per-call iterator cleanup. The Go span includes the binding
and its callbacks. Host-complete time also covers typed input encoding
and typed response decoding. For a Rust reply this includes serializing
the typed `Reply`, and for a successful execute it includes deserializing
the typed `Response` and its submessages, events, and attributes. Contracts'
ordinary application messages arrive as bytes in both hosts. The per-entry
totals subtract each nested call's host span from its parent's spans.

For each Go sample, `endblock_wall_ms` comes from the same EndBlock
timer as E0. The measurement ends before Commit. The record
`outside_vm_ms` is the paired EndBlock wall time minus the sum of
host-complete VM spans in that sample.

## Replay Another Trace

For E6, put the knob contract in a directory as `<sha256>.wasm` and
provide a [trace](../TRACE.md) and a cache directory owned by the run.

```sh
contrib/wasmbench/rust-replay/target/release/rust-replay \
  /absolute/path/trace.jsonl /absolute/path/wasm /absolute/path/cache
```

Both modes compare raw response bytes. Fair mode also compares VM gas,
including the Go store's namespace and iterator seek charges. Bare
mode omits store gas charges. Streaming mode prints raw `total_ns` and
`entry_ns` fields for each sample and a `host` object with the corresponding
host-complete timings.
