# Governance System Contract

`x-gov` holds proposals, deposits and votes, closes proposals at the end of a
block, and asks the host to run the messages of passed ones. The Go package
`x/gov` keeps the protobuf messages, queries, events and genesis format, and
uses the native module until an instance is registered for role `x/gov`.

## Closing Proposals

The host sends `end_block` until nothing is due. Each call does one bounded
step, saved in `closing`:

1. Tally one page of votes.
2. Refund or burn one page of deposits.
3. Run the messages. They succeed or fail together.

Proposals below the minimum deposit skip the tally and are deleted. The gov
module account holds all deposits and signs the messages, so balances and
authorities keep their addresses.

## Differences From the Go Module

- The messages of one proposal share a gas limit of 500 million. Go has none.
- A rejected transaction reports a Wasm error code instead of an x/gov code.
- Queries list votes and deposits by address text instead of address bytes.
- If a close step fails, the adapter records the proposal as failed and
  continues with the next due proposal. All pages of the failed close roll
  back together. Deposits stay in the module account with their records. If the
  result cannot be saved, the adapter stops until the next block.

## Tests

`cargo test -p x-gov` covers the contract alone. The parity test in `x/gov`
runs it beside the Go module. It needs two artifacts:

```sh
RUSTFLAGS="-C link-arg=-s" cargo +1.86.0 build --release \
  --target wasm32-unknown-unknown -p x-gov --lib --example staking_fixture
out=target/wasm32-unknown-unknown/release
mkdir -p wasm-contracts/artifacts
wasm-opt -Os $out/x_gov.wasm -o wasm-contracts/artifacts/x_gov.wasm
wasm-opt -Os $out/examples/staking_fixture.wasm \
  -o wasm-contracts/artifacts/x_gov_staking_fixture.wasm
go test ./x/gov/
```

The VM rejects the output of newer Rust versions without further lowering.
`wasm-opt` is Binaryen 116, the version in the optimizer image.
