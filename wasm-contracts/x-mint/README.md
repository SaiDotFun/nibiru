# Mint System Contract

The `x-mint-wasm` upgrade imports the mint parameters, period, and skipped
epochs. The Wasm registry identifies the canonical instance for role
`x/mint`. At earlier heights the Go keeper reads the original `inflation`
store. Genesis export reads the contract state directly, so it works without
a block timestamp.

## Upgrade Boundary

Fresh chains and imports without a registered mint contract keep native
issuance. Genesis restores a registered instance only after validating its
metadata and state. Only the separate `x-mint-wasm` plan creates the contract.

Validators must switch to the binary containing these changes at a coordinated
upgrade height, even if mint stays native. For example, the legacy inflation
toggle now checks the registry. A missing seven-byte role key costs 1,021
additional gas at default SDK prices. Wasm migration and admin changes also
read the registry. Gas used affects the block results hash, so replay earlier
transactions with the previous binary.

## Parameter Changes

Send a CosmWasm `MsgExecuteContract` to the registered instance without funds.
The contract checks the sender against the live `x/sudo` root and
`chain_params` role. Legacy parameter messages forward the caller's address.
For example, these two execute payloads pause issuance and change the
configured period length, respectively.

```json
{"toggle_inflation":{"enabled":false}}
```

```json
{"edit_params":{"epochs_per_period":"30"}}
```

## Queries

The gRPC adapters read parameters and counters from the contract's `state`
item. The contract computes the provision and annualized inflation rate.
The smart queries `{"circulating_supply":{}}` and `{"inflation_rate":{}}`
read the stored bank supply through the typed `BankSupply` helper. An explicit `supply` field
overrides that input for calculation, so callers looking for the actual
supply should omit it. The fixed gRPC queries pass the bank snapshot in
this field because they run without callbacks.

## Issuance Every 3,600 Blocks

Only the chain adapter can execute `harvest` and `after_epoch_end`.
Every 3,600 blocks, after the epoch module runs, the adapter passes
the current day number, elapsed nanoseconds and duration. The daily
callback settles the remainder even if the height falls between harvests.
On a boundary block the new day has zero elapsed time, so mint skips the
intermediate call. Midday activation includes time since the day started.
The daily scheduler still advances once after a long halt.

The first enabled harvest fixes the day's polynomial and distribution.
Compute the three daily budgets in whole unibi using the native truncation
rules. For each budget B, pay the difference between the cumulative amounts
at the new and previous positions, each rounded down. A day worth 103
unibi split 30, 30 and 43 pays 24 by quarter-day, 76 by three quarters
and 103 by close. The new issuance is the sum of the three increments.
The reserve also receives any balance already in the inflation account.

The inflation switch applies to the entire interval since the last
successful check. If issuance is off at the check, advance the cursor
without paying. If it is on, pay the full interval. Multiple toggles
between checks have the same effect as the final setting. A toggle
never reverses an earlier payment.

The Wasm store preserves the cursor across restarts and genesis export.
The host commits it with the transfers and events. A failed harvest leaves
the cursor unchanged, and the next successful call in the same day pays
the missed time. A failed close leaves the day open. The next successful
call, a harvest or a close, first closes that day with its stored quote
and pays the rest. A day with no successful call at all closes as a whole
day at the current parameters. One call closes at most seven late days so
its gas stays bounded; the following calls resume from the cursor. A
partially paid day still counts toward the period. A day with no enabled
payment increments the skipped count.
A harvest whose elapsed time is behind the cursor fails with "invalid
harvest interval" and changes nothing. This happens after an import whose
genesis time is earlier than the exported block time. Harvests resume once
block time passes the cursor; the day still settles in full.

A call mints the sum of its payments with one set of transfers and emits
one inflation event per day it settled. The event amount is that day's
part. Its provision is the daily quote, and the epoch number can repeat.

The contract returns ordered messages to mint into the inflation account,
pay the fee collector, fund the community pool, and send the remainder to
the live sudo root. The remainder includes rounding dust and the account's
prior balance. The chain supplies the inflation account address at
instantiation and verifies it during genesis import. The contract uses the
`BankBalances` helper to read that account. Missing amounts count as zero.
A decoding error stops the calculation before dispatch. All amounts are known before dispatch. The last message
provides the values for the legacy SDK events.

The host commits the counter changes, payouts, and events together. A failed
message discards the entire callback. A positive provision below one unibi
counts toward the period and emits the inflation event without moving coins.


## Activation

Deploy the matching module reader VM and Go host before activating this
bytecode. The node pins the mint code at activation and restores its pin
on startup. The custom permission query remains in Go.

The upgrade handler then sends a harvest with zero elapsed time. It pays
nothing and stores a cursor for the current day, so that day is still paid
if every call fails until a later day.

The embedded checksum and predicted address change with this build.
The upgrade targets native inflation state. It cannot replace a running
instance of the earlier adminless draft. A chain that activated that
draft needs a separate migration before adopting this build.
