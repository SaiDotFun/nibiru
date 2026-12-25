# When Does an X Contract Take Over a Module?

**Proposed decision.** Transfer authority over each state record once, at
genesis or in an approved upgrade. Keep a single owner for reads and writes.
Shipping contract bytecode in a node leaves the existing implementation in
charge until the chain activates the contract.

## What Activation Means

An *X contract* is a WebAssembly contract that the chain appoints to perform
a protocol role. The *host* is the node code that calls the contract and
checks requests for native operations. In the [registry prototype][registry],
a role such as `x/mint` identifies one contract address. A second instance of
the same code receives no authority from that binding.

[Contract-owned upgrades](./08-contract-owned-upgrades.md) illustrate how to
divide responsibility. The contract owns the pending request. The node still
selects local migration functions and opens the database. The native
[upgrade keeper](../x/upgrade/keeper/contract.go) connects those operations.
A port can preserve the public interface while changing where the data lives.

## Transfer State Together

The proposed [activation helper][activation] groups all contracts that must
switch together. It uses a temporary view of state. The parent sees the
changes only if the entire group succeeds.

1. Identify the records each contract will own. The [mapping inventory][mapping]
   classifies each key prefix. Account for keys that stay with the host and
   reject unfamiliar prefixes.
2. Instantiate each contract at its expected address. For a small module,
   pass a snapshot in the initialization message. For a large module, write
   records in deterministic order so initialization need not fit every
   account into one message.
3. Read back the snapshot or replay the record stream and compare the
   expected bytes with contract storage. Check the instance, code checksum,
   and required fields for every member of the group.
4. Once every check passes, remove only the specified legacy keys, register
   each role, and pin its code in the Wasm cache. Commit the group together.
   Removing an entire store requires a [separate decision](./12-module-retirement.md).

For example, suppose a bank migration reads two balances of 70 and 30 units
and a supply of 100. Accidentally writing 60 and 40 preserves the total.
Comparing each record catches the error. If a related staking contract also
staged successfully, the failed bank check still discards both migrations.

## Enforce the Role on Every Call

The host checks the address that emitted a privileged request. If the
registered contract calls a helper contract, the helper cannot inherit the
caller's authority. [Ordinary transaction grants][grants] enumerate allowed
operations. A block callback receives its own gas limit and permissions.
If it fails, discard its writes and events. The [mint prototype][mint] logs
a failed callback and returns. Running Go issuance as a fallback could
pay against stale state. Whether the protocol owes a later payment is a
separate economic decision.

## Verify Activation and Recovery

Use [paired execution tests][parity] to run identical messages and blocks
on a native chain and a contract chain. Compare balances, queries, errors,
and events after each step. The storage layouts can produce different
application hashes even when those results agree.

Rehearse a failed import, repeated activation, restart, and genesis restore.
On an activated chain, validate the registered instance before using it.
A missing instance must stop recovery. Creating a fresh one could reset
the module's history. Check that a successful restore preserves grants and
produces the same next block as an uninterrupted activated node.

[registry]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/x/wasm/keeper/x_contract.go
[activation]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/x/wasm/xcontract/xcontract.go
[mapping]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/x/wasm/xcontract/mapping/README.md
[grants]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/x/wasm/keeper/x_contract_grants.go
[mint]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/x/mint/keeper/hooks.go
[parity]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/app/xcontracttest/harness.go
