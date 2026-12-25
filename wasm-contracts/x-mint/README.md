# Mint System Contract

This crate ports the policy and counters from the Go `x/mint` module.
The Go node still runs the existing module. Its bank, distribution, and
`x/sudo` keepers remain responsible for coin movements.
The Go module and store retain the existing `inflation` identifier.

## Go Adapter Contract

The upgrade handler imports the existing params, period, and skipped epoch
counter. Params use LegacyDec strings and counters use CosmWasm `Uint64`
strings. The host keeps the current protobuf query and transaction routes.
It checks the caller against the live `x/sudo` root or `chain_params` role
before routing parameter edits and toggles to the host-only `sudo` entry point.
The inflation-rate and circulating-supply gRPC adapters still need bank supply.

At the existing daily epoch callback position, the host reads `plan_epoch`.
It completes `CountSkipped` with no allocation and skips `Ignore` and
`NoProvision`. For `Allocate`, the Go adapter preserves the existing operation
order:

1. Mint the unibi amount to the inflation module account.
2. Send the truncated staking share to the fee collector.
3. Fund the distribution community pool with the truncated community share.
4. Send the whole remaining unibi balance to the current `x/sudo` root.
5. Emit the typed distribution event and complete the epoch on success.
   The contract returns the provision, minted amount, and effective epoch
   number for the adapter's existing inflation event.

The strategic reserve receives the actual remaining balance, including
rounding dust or a balance already present before this mint. The Go hook
currently logs allocation failures and returns. Earlier bank writes can
survive when a later operation fails. The failed callback leaves the period
counter and the final inflation event untouched. Keeping or changing that
partial-write behavior is part of adapter review. The contract grants no
bank permissions.

The Go code checks the decimal provision for positivity before truncating
the mint amount. A positive provision below one unibi therefore still
produces an allocation plan with zero coins. Exercise that case against
the native hook and its telemetry when validating the adapter.

Contract tests use the existing Go calculation for expected values at
periods 0, 1, 12, 95, and 96. Integration still needs the state import, legacy
API adapters, and callback replay, including allocation failures and event
ordering.
