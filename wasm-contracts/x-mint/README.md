# Mint System Contract

The `x-mint-wasm` software upgrade imports the existing mint parameters,
period, and skipped epochs into the contract. The native `inflation` store
keeps the contract address. The Go keeper continues to read its original
state at heights before activation. A fresh genesis creates the contract
after Wasm initializes. An exported genesis restores the same instance and
checks that its state matches the legacy genesis view.

The native adapter checks the live `x/sudo` root or `chain_params` role before
forwarding parameter edits and toggles. The contract accepts mutations only
from that adapter and rejects attached funds. The same gRPC, REST, CLI, and
Stargate interfaces remain available. The adapter reads params and counters
directly from contract storage, including during genesis export. Provision
queries run a metered Wasm call with chain callbacks disabled, so a Stargate
caller keeps the same query depth budget. Inflation-rate and circulating
supply also use the native bank supply.

## Daily Issuance

The existing daily epoch callback reads `plan_epoch`. It completes
`CountSkipped` without allocating coins and skips `Ignore` and `NoProvision`.
For `Allocate`, the adapter does the following:

1. Mint the truncated amount to the inflation module account.
2. Send the staking share to the fee collector.
3. Fund the distribution community pool.
4. Send the remaining unibi balance to the current `x/sudo` root, including
   rounding dust or a preexisting balance.
5. Emit the distribution event, complete the epoch, and emit the legacy
   inflation event with the contract's period provision and effective epoch.

A bank operation can fail after earlier operations succeeded. The native
adapter preserves those earlier writes and leaves the period and final
inflation event untouched. A failed contract completion discards the
allocation together with the contract write. A positive provision below one
unibi completes the epoch without minting or moving coins.

The issuance schedule still uses the configured number of daily epochs per
period. Contract tests compare provisions at periods 0, 1, 12, 95, and 96.
App tests exercise the upgrade on a daily boundary and compare bank balances,
legacy queries, and event order across the cutover.
