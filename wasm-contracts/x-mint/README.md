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

## Daily Issuance

Only the chain adapter can execute `after_epoch_end`. For a daily epoch the
contract handles pauses, evaluates the polynomial at the current period,
and divides the period budget by the number of eligible days. It truncates
the provision to whole unibi before calculating payouts.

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

The embedded checksum and predicted address change with this build.
The upgrade targets native inflation state. It cannot replace a running
instance of the earlier adminless draft. A chain that activated that
draft needs a separate migration before adopting this build.
