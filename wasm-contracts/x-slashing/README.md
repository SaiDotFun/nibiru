# x-slashing

This contract counts the blocks each validator misses, jails validators that
miss too many, and tombstones validators that sign two blocks at one height.
It covers the Go modules x/slashing and x/evidence.

## Host Calls

The host sends one `begin_block` sudo message at every height. It carries the
votes of the last commit and any evidence. `signed` is true for commit and nil
votes. The contract handles the votes in order, then the evidence. The host
must fail the block if the call fails, and it must not skip a height, because
a validator's position in the window comes from the block height.

When a validator needs a slash, the contract sends `slash` to x/staking and
saves the rest of the block. The reply carries the burned amount, reports the
event and continues. A slash can jail a second validator by taking stake it
received in a redelegation, so the contract reads the jail status again after
each slash.

The host also passes on x/staking's `after_validator_bonded` hook.

After restoring the contract from an exported genesis, the host sends
`settle` once, at the import height. While the contract counts a validator,
its stored offset and missed count lag behind; queries and the export add the
live values. `settle` stores them, so the stored records equal the native
genesis that the host checks them against.
`src/staking.rs` lists the messages and queries x/staking must answer. The
contract asks the host for the address registered as `x/staking` each time.

## Storage

| Key | Value |
|---|---|
| `params`, `authority` | JSON |
| `info` / address | JSON: start height, offset, jail end, tombstone, count |
| `running` | 20-byte address and 8-byte base height per validator |
| `misses` | 8-byte missed count per validator, in `running` order |
| `chunks` / address / u32 | 256 window slots, bit `i % 8` of byte `i / 8` |
| `evidence` / hash | JSON, keyed by the same hash as x/evidence |

A validator is in `running` while its votes count. Its offset is the height
minus its base height, so a signed block changes no record. A miss rewrites
`misses` and one 32-byte chunk. The contract reads a chunk only when the
validator has misses in its window. It moves the offset and count back to
`info` when the validator is jailed or leaves the set.

To import Go state, write `info` with the Go offset and count, and set one bit
per missed slot. Leave out chunks without misses, `running` and `misses`. The
first block creates the last two. The count must equal the number of set bits.
Slots keep their Go index, including those past a window that was made smaller.

## Activation

The Go side is in `x/slashing`. `BindWasm` connects the native slashing and
evidence keepers to the contract. Nothing changes until an upgrade registers
the role `x/slashing`. From that block the native modules pass on their begin
block, messages, queries and genesis export.

`Activation` describes the contract for `xcontract.ActivateAll`. Activate it
together with x-staking, which it calls. The import covers the slashing store
and the double-sign records of x/evidence. It then empties the slashing store.
The old records in the evidence store stay there unread.

One difference is visible in events. The Wasm module sorts the attributes of
the bank events in a slash by key.

## Storage Written per Block

Mean over the second half of each run, for 21 validators. Bytes are keys plus
new values, and each changed key counts once per block.

| Votes | Go | Contract |
|---|---|---|
| All signed | 21 records, 1,701 bytes | 0 |
| 1% missed at random, 300-block window | 21.4 records, 1,756 bytes | 0.8 records, 91 bytes |
| One validator offline, 35,000-block window | 22 records, 1,736 bytes | 2 records, 240 bytes |

Go rewrites every validator's signing record in each block, because the record
holds the offset. A 1,024-slot chunk would hold 96 more bytes, so the offline
case would write 336 bytes instead of 240. The cost of smaller chunks is up to
137 deletes when a validator is jailed, against 35.

## Tests

`parity/parity_test.go` runs the Go slashing, evidence and staking keepers on a
random history and records the inputs, slashes, events and a digest of the
state after every block. The Rust tests replay it through the contract.

```sh
go test ./wasm-contracts/x-slashing/parity
cargo test -p x-slashing
```

`TestSlashingContractMatchesModule` in `x/wasm/keeper` runs two chains with the
same random blocks and activates the contracts on one of them, in the Wasm VM.
It needs `X_STAKING_WASM` and `X_SLASHING_WASM` and is skipped without them.

Set `UPDATE_PARITY=1` on the Go test to record `testdata/parity.json` again.
For longer histories and the measurements above, set `X_SLASHING_TRACES` to an
empty directory for the Go test, then run
`cargo test -p x-slashing -- --ignored --nocapture` with the same variable.
