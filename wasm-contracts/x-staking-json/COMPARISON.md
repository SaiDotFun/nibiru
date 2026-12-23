# Two Storage Layouts for x-staking

- **Design A** ([x-staking](../x-staking)) keeps the Go module's keys and
  protobuf values. Activation copies the records unchanged.
- **Design B** (this crate) stores typed Rust structs as JSON through the
  storage maps of `nibiru-std`. Activation converts every record.

Messages, answers, errors and effects are the same. Only storage differs.

## Recommendation

Choose A. Activation then has nothing to convert, and Go code can keep decoding
the records with the types it has. A also uses less gas for every call measured
except the lookup of one delegation.

B halves the size of a delegation and its values are readable in a raw dump.
On mainnet the saving is about 7 MB. That does not pay for a converter, a second
set of Go decoders, and a rewrite of every staking record in one upgrade block.

I would reconsider B only if no Go code had to read staking state, and the chain
could start from an empty store.

## Bytes per Record

Averages of key plus value, from the contracts' own stores after the same random
calls (`TestRecordSizes`). The addresses there mix 20 and 32 bytes. Most kinds
have one to nine records in that data, so read these as typical sizes.

| Record | A | B |
|---|---|---|
| Delegation | 187 | 90 |
| Validator | 321 | 698 |
| Unbonding delegation | 202 | 188 |
| Redelegation | 298 | 240 |
| Unbonding queue slot | 149 | 147 |
| Redelegation queue slot | 202 | 203 |
| Index entry of an unbonding | 56 | 81 |
| Index entry of a redelegation | 77 | 100 |
| Params | 38 | 166 |

B's delegation is small because the value holds only the shares. The addresses
are already in the key. B's validator is large because of field names and
because the public key is a list of 32 numbers. Base64 would save about 80
bytes there.

A store with 100 validators and 50,000 delegations takes 8.70 MB in A and
4.55 MB in B. Mainnet had 80,986 delegations and 144 validators on December 23,
2026.

## Gas and Time

`bench/` runs both contracts in our Wasm VM, in one process, on the same calls,
and stops if an answer differs. The store has 100 validators and 50,000
delegations. Both files were built with Rust 1.86 and `wasm-opt -Os`. Gas is
storage gas plus Wasm gas, and is the same in every run. Time is the median with
Cranelift, on a busy 12-core machine, so only compare times within a row.

| Call | Gas A | Gas B | B Against A | µs A | µs B |
|---|---|---|---|---|---|
| Delegate, new | 36,700 | 47,231 | +29% | 101 | 132 |
| Delegate, more | 37,297 | 47,495 | +27% | 112 | 138 |
| Undelegate | 68,004 | 80,501 | +18% | 164 | 197 |
| Undelegate, second entry | 69,457 | 84,810 | +22% | 163 | 190 |
| Undelegate, 300 in one block | 560,957 | 601,458 | +7% | 358 | 3,226 |
| Cancel unbonding | 51,599 | 63,139 | +22% | 111 | 127 |
| Redelegate | 115,975 | 139,258 | +20% | 291 | 375 |
| Edit validator | 21,297 | 34,125 | +60% | 68 | 102 |
| Slash, 3 unbondings and 3 redelegations | 241,139 | 290,475 | +20% | 722 | 721 |
| End of block, no change | 86,022 | 101,463 | +18% | 371 | 479 |
| Query one validator | 3,101 | 4,326 | +40% | 64 | 79 |
| Query one delegation | 1,923 | 1,624 | -16% | 35 | 30 |
| Query consensus status of 100 validators | 387,730 | 526,024 | +36% | 1,624 | 3,505 |
| Query the last 100 validators | 324,878 | 450,926 | +39% | 5,340 | 6,587 |

- B costs more because nearly every call reads and writes a validator, and that
  record is twice as large.
- The table leaves out the 60,000 gas for entering a contract, which both pay.
  With it, a new delegation costs 11% more in B.
- Unbondings that end at the same time share one queue record. In the 300-call
  row, each call rewrites a record with 150 entries on average. JSON parsing
  makes that nine times slower in B. The most unbondings seen in one mainnet
  block is 20.
- The host's work on effects, such as moving coins, is outside the benchmark.
  It is the same for both.

## Activation of One Million Delegations

`convert/activation_test.go` reads the records from IAVL on Pebble, writes them
to another store, commits, and then checks them by a second pass, as the
activation code does. One million is 12 times mainnet.

| Step | A, Run 1 | B, Run 1 | A, Run 2 | B, Run 2 |
|---|---|---|---|---|
| Read, and convert in B | 0.5 s | 6.7 s | 0.8 s | 8.2 s |
| Read, convert and write | 4.7 s | 11.1 s | 11.4 s | 19.9 s |
| Commit | 24.4 s | 19.7 s | 53.9 s | 34.7 s |
| Check | 3.9 s | 20.4 s | 18.2 s | 32.2 s |
| Total | 33.0 s | 51.2 s | 83.5 s | 86.8 s |

A ran first in run 1, and B in run 2. Other jobs loaded the machine, and that
moved the totals more than the format did. Two results held in both runs:
converting costs B 6 to 8 seconds of CPU per pass, and B commits faster because
it writes half the bytes. At mainnet's size either design takes a few seconds,
so activation time should not decide this.

The test holds delegations only. It does not run the real upgrade handler.

## Code Size

Lines without blanks, comments and tests.

| Part | A | B |
|---|---|---|
| `state.rs` | 353 | 420 |
| Protobuf encoding in `types.rs` | 270 | 0 |
| `queues.rs` and `valset.rs` | 317 | 204 |
| Go converter, both directions | 0 | 622 |
| Total | 940 | 1,246 |
| Wasm file, bytes | 550,699 | 575,737 |

About 170 of the converter's lines read JSON back into Go types. B's shorter
`queues.rs` and `valset.rs` come from moving storage access into `state.rs`,
which A could do too.

## Go Queries and Explorers

In both designs the records leave the `staking` store for the contract's store.
Raw `/store/staking` reads and proofs stop working either way. gRPC and REST
clients keep working if the node still answers the 14 staking queries.

| Reader | A | B |
|---|---|---|
| The 14 gRPC queries, and REST | Point the existing keeper at the contract's prefix, or ask the contract | Ask the contract, or translate each key and value |
| 43 iterator and prefix uses in the staking keeper | Same keys and order | New key builders and paging. Not written |
| `app/export.go` | Same decoding | Needs `FromJSON` for every record |
| Contracts that read `StakingValidators` or `StakingDelegations` raw | Same bytes after a change of store and prefix | Need a protobuf copy made for them |

Neither contract keeps the recent block headers of the Go store (`0x50`). The
EVM's `BLOCKHASH` reads them, so Go must keep them somewhere in both designs.

I read this from the code. I did not run a node with either design, and I did
not check explorers that read a node's database directly.

## What Can Go Wrong in the Conversion

`convert/` stops with an error in the first five cases. Its tests cover them.

1. **Text that is not UTF-8.** Go accepts any bytes in a validator's
   description. JSON cannot hold them.
2. **Values out of range.** Times outside 1970 to 2262 and amounts above 128
   bits do not fit the contract's types.
3. **Addresses that disagree.** B drops the addresses that repeat the key. If
   key and value differed, one of them would be lost.
4. **Unbonding holds.** B has no field for them. Mainnet has none.
5. **Other key types.** B keeps only ed25519 consensus keys. Mainnet has no
   others.
6. **A different order.** Go's keys sort shorter addresses first, and plain
   address keys do not. Order decides power ties and who is slashed first. B
   handles both cases, with tests. The lists of last validators and of one
   account's delegations still differ from Go when a contract runs a validator.
7. **A mistake in the converter.** It would change stake in every record at one
   height, with no old copy in the same format to compare. The tests compare
   all 16 kinds of record with what the contracts write, in both directions.
   They have not run on a mainnet export.

A has a smaller form of cases 1, 2 and 4. It copies a bad record without
looking, and the contract fails when it first reads it, maybe days later. So A
should still decode every record once at activation. A read of mainnet on
December 23 found no such record.

## How to Repeat This

```bash
# Behavior: the same random calls to both contracts.
cargo test -p x-staking-json
# Converter, record sizes and a small activation.
go test -tags pebbledb -v ./wasm-contracts/x-staking-json/convert
# Activation of one million records.
go test -tags pebbledb -v -run TestActivation \
  ./wasm-contracts/x-staking-json/convert -args -activation 1000000
# Gas and time. Rust 1.86, because newer versions emit bulk-memory
# instructions, which our VM refuses.
RUSTFLAGS='-C link-arg=-s' cargo +1.86.0 build --release --lib \
  --target wasm32-unknown-unknown -p x-staking -p x-staking-json
cd wasm-contracts/x-staking-json/bench
cargo run --release --features cranelift -- A.wasm B.wasm
```

Behavior was compared over 2,400 random blocks and about 4,500 successful
calls. The two contracts gave the same effects, errors and answers, apart from
the list order in case 6.
