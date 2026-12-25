# x-distribution

System contract for staking rewards, validator commission and the community
pool. It replaces the Go module `x/distribution` and keeps its F1 accounting,
rounding and payout order.

## Who Calls It

| Entry | Caller | Purpose |
| --- | --- | --- |
| `sudo begin_block` | Host | Split the last block's fees among its voters |
| `sudo hooks` | Host, with the hooks of one staking call | End periods, pay rewards, record slashes |
| `sudo community_pool_funded` | Host | Record coins a native module moved to the pool |
| `execute` | Delegators, operators, governance | Withdraw, set a withdraw address, fund or spend the pool |

The contract holds no coins. They stay in the distribution module account, and
the contract asks the host to pay from it. Staking hooks carry the staking
values they need. Withdrawals and queries read the contract registered for role
`x/staking`.

## Accounting

A validator's rewards accumulate in its current period. A change of stake or a
slash ends the period and stores the rewards per token up to that point. A
delegation earns its stake times the difference between two stored ratios.
Payments round down to whole coins, and the fractions go to the community pool.
Commission fractions stay with the validator.

Every coin received is paid out or held as outstanding rewards or community
pool. Query `{"holdings":{}}` returns the held amount. Its whole part equals the
module account's balance.

## Differences From the Go Module

- One record per validator holds the period, current rewards, commission and
  outstanding rewards, which Go stores in three records.
- The previous proposer is not stored. Only genesis export read it.
- The host rejects empty event attributes, so an event for zero coins has no
  `amount`. Go emits an empty one.
- Query `validator_slashes` pages by height. The gRPC query filters by period.

## Tests

`parity/trace_test.go` runs random operations on the Go keeper and checks them
against `testdata/trace.jsonl`. The Rust tests replay that file and compare
state, payments, events and errors after every step.

```bash
cargo test -p x-distribution
go test ./wasm-contracts/x-distribution/parity/
```

To replay a longer recording:

```bash
go test ./wasm-contracts/x-distribution/parity/ -args -seeds=20 -steps=1000 -out=/path/trace.jsonl
XDIST_TRACE=/path/trace.jsonl cargo test -p x-distribution matches_go_module
```
