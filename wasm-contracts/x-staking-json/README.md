# x-staking-json

[x-staking](../x-staking) with a different storage layer, built to compare the
two before choosing one. x-staking keeps the Go module's keys and protobuf
values. This crate keeps typed structs as JSON in the storage maps of
`nibiru-std`. [COMPARISON.md](COMPARISON.md) has the results.

Messages, answers, errors, events and effects are the same. `src/lib.rs`
compiles x-staking's own source for them, so only `state.rs` and the three files
that reach into storage are here.

- `src/state.rs`: the layout.
- `tests/side_by_side.rs`: random calls sent to both contracts.
- `convert/`: Go code that turns a record of the Go store into a record of this
  store, and back.
- `bench/`: gas and time of each call in the Wasm VM.

```bash
cargo test -p x-staking-json
go test -tags pebbledb ./wasm-contracts/x-staking-json/convert
```

COMPARISON.md also has the commands for the benchmark and the activation test.
