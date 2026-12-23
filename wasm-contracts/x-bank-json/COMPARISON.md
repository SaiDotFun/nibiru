# Two Storage Designs for x-bank

**Design A** (`x-bank`) keeps the Go bank store's keys and values. An upgrade
copies the records. **Design B** (`x-bank-json`) stores typed Rust values as
JSON behind `cw_state` maps. An upgrade converts every record.

Both compile the same source files except `state.rs`. Everything below is
therefore the cost of the format.

## Recommendation

Choose A for bank.

Most of a bank record is one integer, and A already stores balances and supply
as decimal text. B only adds quotes and a longer key. The one record type that
JSON makes readable is denom metadata, and mainnet has 18 of those. In return, B
rewrites every balance on the chain at an upgrade, costs 3.5% more gas on a Sai
trade, and needs a second definition of the layout in Go.

B has two real advantages. Its state layer is 107 lines shorter and follows the
rule that contract storage is JSON. It also makes small EVM transfers 18%
cheaper in gas, because Go's wei record is large. Neither pays for converting
all the money on the chain.

The conversion itself works: it is fast and it passes the tests below. If one
format for all contracts matters more than these costs, B is safe to pick after
a rehearsal on a mainnet export. This result is for bank only. Staking records
are real structs, so the answer there can differ.

## Bytes per Record

Key plus value, without the 33 bytes that the Wasm module puts before every
key. Addresses have 20 bytes, and `n` is the number of digits.

| Record | A | B | Change |
|---|--:|--:|--:|
| `unibi` balance | 27 + n | 38 + n | +11 |
| `unibi` holder index | 29 | 37 | +8 |
| `unibi` supply | 6 + n | 15 + n | +9 |
| Wei remainder, 12 digits | 77 | 39 | -38 |
| Metadata of a bridged USDC | 207 | 376 | +169 |

One million records, half balances and half index, average 32.9 bytes in A and
42.4 in B. That is 9.5 MB more, before the store's own overhead.

Mainnet had 1,637,257 bank records with 66 MB of keys and values at height
52,536,008, as m16 counted in `x/wasm/xcontract/mapping/README.md`. B would add
at most about 16 MB to that. The estimate takes every record as a balance or an
index entry, which grow by 9.5 bytes on average. Each wei remainder lowers it.

## Gas and Time per Operation

From m15's `BenchmarkBank`, on the Go node with Cranelift, pinned code and warm
caches. Gas and store calls are exact. Times are the median of three runs of
1,000 operations on a machine with a load of about 25. They vary by up to a
factor of two between runs, so they do not rank the designs.

| Operation | Go x/bank gas | A gas | B gas | B against A | A us | B us |
|---|--:|--:|--:|--:|--:|--:|
| Signed send | 16,014 | 18,747 | 19,494 | +4.0% | 256 | 229 |
| Fee deduction | 14,615 | 16,850 | 17,594 | +4.4% | 237 | 236 |
| Attached funds | 19,714 | 22,194 | 22,936 | +3.3% | 274 | 479 |
| Bank calls of a Sai trade | 72,157 | 83,166 | 86,083 | +3.5% | 1,075 | 1,394 |
| Raw balance read by Go | 1,162 | 1,261 | 1,294 | +2.6% | 12 | 20 |
| Raw unibi and wei read by Go | not run | 2,651 | 2,546 | -4.0% | 20 | 12 |

Reads and writes are equal in every row.

`examples/compare.rs` covers operations that `BenchmarkBank` lacks. It calls
both contracts in the VM with records in memory, so its times leave out the Go
host and the database. Times are the median of three runs of 2,000 calls.

| Operation | A gas | B gas | B against A | A us | B us |
|---|--:|--:|--:|--:|--:|
| Send to a new holder | 23,188 | 24,177 | +4.3% | 60 | 61 |
| EVM transfer below one unibi | 13,470 | 10,981 | -18.5% | 27 | 28 |
| EVM transfer of 1.5 unibi | 24,262 | 22,524 | -7.2% | 33 | 39 |
| Mint to an account | 19,237 | 19,915 | +3.5% | 71 | 73 |
| Metadata query | 1,905 | 2,456 | +28.9% | 19 | 26 |
| Query of 100 holders | 176,457 | 182,503 | +3.4% | 1,120 | 1,107 |

The gas difference is almost all key and value bytes. Running the code itself
costs B 15 to 44 more gas in each of these operations except the holder query,
where it costs 346.

## Activation of One Million Records

`BenchmarkActivation` writes the records into the Wasm store (IAVL on
GoLevelDB), reads every one back to compare it, and commits.

| Step | A | B |
|---|--:|--:|
| Convert, CPU only | 0 s | 0.9 s |
| Write | 5.1 to 6.6 s | 5.1 to 10.1 s |
| Check | 0.8 to 0.9 s | 1.2 to 2.2 s |
| Commit | 36 to 50 s | 34 to 60 s |
| Whole run | 42 to 56 s | 41 to 73 s |

Three runs each, with other builds on the machine. The ranges overlap. Speed is
no reason to reject B, because the commit takes most of the time in both.

Mainnet's 1,637,257 bank records are 1.64 times this test. In proportion that is
69 to 92 s for A and 67 to 119 s for B, on this machine and under this load. I
did not measure at that size. I also did not run this on the flat store, which
should be in place before bank moves.

## Code Size

| Part | A | B |
|---|--:|--:|
| `state.rs`, lines without comments and blanks | 365 | 258 |
| Go converter | 0 | 150 lines |
| Contract, optimized | 465,418 bytes | 472,729 bytes |
| Contract, gzip | 156,096 bytes | 158,065 bytes |

The Go converter can be deleted after the upgrade.

## Go Queries and Explorers

Explorers and wallets use the bank gRPC and REST queries, so what matters is
that Go can still answer them.

- **Both designs.** The Go query server must read the contract's part of the
  Wasm store instead of the bank store. Responses keep their form. Raw ABCI
  queries on `/store/bank/key`, and proofs from them, stop working in both.
- **A.** The Go code that decodes and pages through records stays as it is,
  apart from send flags and params, which both designs move into `policy`.
- **B.** Go needs new key prefixes and decoders for balances, supply, metadata,
  holders and wei. Pages of balances and supply keep their order and page
  tokens. `DenomOwners` changes both: Go sorts by address length first, B by
  address bytes. A client in the middle of that list at the upgrade has to
  start again.

I have not written this query adapter for either design.

## What Can Go Wrong in the Conversion

A conversion error either stops the upgrade on every validator or, worse,
changes a balance without an error. These are the cases I found, and what
`convert.go` does.

- **Balances in the old protobuf form.** Go still reads them. The converter
  rejects them, so m16's `MapBank` must rewrite them first, as it does today.
  A needs the same rewrite.
- **Missing and null fields.** Go's JSON tags leave out empty fields, and a nil
  list becomes `null`. The contract could read neither. The converter has its
  own structs and always writes a list.
- **Text that is not UTF-8.** Go's JSON encoder replaces such bytes without an
  error. The converter rejects them instead. That would stop the upgrade, so
  scan mainnet metadata first.
- **Text escapes.** Go writes U+2028 as `\u2028`, Rust writes it raw. The value
  is equal, the bytes are not. A test shows that the contract reads Go's form.
- **Two definitions of the layout.** `convert.go` and `state.rs` must agree on
  every key. Reading records back after the import cannot find a shared
  mistake, because it compares the converter with itself. The tests below can.

A copy has none of the last four problems.

## Evidence

- `both_designs_agree_and_conserve`: 3,000 random operations on both contracts
  give the same results, events and query answers. Supply and wei add up.
- `TestConvertedStateEqualsNativeState`: converting A's records after those
  operations gives the records that B wrote itself.
- `matches_the_go_keeper`: B starts from converted Go keeper records, replays
  the 600 operations m14 recorded on the Go keeper, and ends with the same
  results, events and records.
- `TestConvertRejects`: malformed records fail.

Not verified: converting real mainnet records, an activation through m2's helper or
together with m16's `MapBank`, and timing on a quiet machine.

## Run It Again

```bash
cargo test -p x-bank-json --lib
go test ./wasm-contracts/x-bank-json
go test ./wasm-contracts/x-bank-json -run '^$' -bench Activation -benchtime 1x

# Build both contracts as x/wasm/keeper/bank_bench_test.go describes, then:
cargo run --release -p x-bank-json --example compare -- \
  target/rust-1.86/x_bank.wasm target/rust-1.86/x_bank_json.wasm

# Needs libwasmvm 1.6.0 built with --features cranelift.
git apply wasm-contracts/x-bank-json/testdata/bank_bench.patch
go test ./x/wasm/keeper -run '^$' -bench BenchmarkBank/x_bank \
  -benchtime 1000x -count 3
```
