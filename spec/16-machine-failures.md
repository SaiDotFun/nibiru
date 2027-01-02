# Keep Machine Failures out of Transaction Results

- Code scope: code that runs while a node executes a block, mainly
  `lib/cosmos-sdk/baseapp`, `lib/cosmos-sdk/store/flat`, `x/wasm`, `evm` and
  `lib/wasmvm`
- Terms: [Machine Failure](../LEXICON.md#machine-failure) and
  [Transaction Failure](../LEXICON.md#transaction-failure)

## Status

Accepted

## Context

Every node runs the transactions of a block and must get the same results. The
header of the next block carries a hash of the state after this block, the *app
hash*. A node whose own hash differs refuses that next block and stops. It
usually has to rejoin from a snapshot, because it saved the different state.

A transaction that fails is normal. It fails on every node for the same reason,
such as too little gas, and the block stays valid. A broken disk is different:
only one node has it. If that node records the transaction as failed, its state
no longer matches the state of the others.

The code has treated both cases alike. Two tests show it:

- **Contract calls.** One of four validators could not write a compiled
  contract to its full disk. The Rust virtual machine returned an error, the Go
  Wasm keeper wrapped it in `ErrExecuteFailed`, and the node recorded seven
  failed calls that succeeded on the other three validators. See
  [the issue](https://github.com/SaiDotFun/nibiru/issues/3401).
- **Database reads.** One read of the state database failed during a bank
  transfer. The store panicked. Method `BaseApp.runTx` recovers every panic,
  so the node recorded a failed transaction and saved a different app hash.

```text
disk error on one node
  -> the store or virtual machine reports an error or panics
  -> code above it recovers and returns "failed"
  -> the node saves a result that no other node has
  -> the node refuses the next block and stops
```

Method `runTx` is not the only place that recovers a panic. Wasm callbacks, EVM
precompiles and governance proposals do too. A contract can then handle the
failure and finish, so the transaction can succeed with a different result.

## Decision

A transaction result depends only on the block and the chain's state. When a
machine failure prevents a node from computing that result, the node refuses
the block: it saves no state or results from the block, logs the cause and
stops. The node keeps the block itself. After a repair and a restart, it runs
the same block again.

1. **Continue without optional work.** A node that cannot write a cache still
   runs the contract. It logs the error.
2. **Record the failure where it happens.** The store or keeper that sees the
   machine failure reports it to the application. Code above it can still
   recover the panic or handle the error, but cannot remove the record.
3. **Check before saving state.** Method `FinalizeBlock` checks the record
   before anything of the block is saved to disk. It checks before it applies
   the block's changes in memory, and again after it computes the app hash,
   because that reads the database too. It returns `baseapp.RestartError`,
   which stops consensus at the last saved state.
4. **Stop only for a known machine failure.** The code must identify the cause,
   such as a failed read of the database or of a contract's stored bytecode. An
   unknown error stays a transaction failure. If unknown errors stopped nodes,
   one transaction that causes such an error everywhere could stop the chain.
5. **Leave work outside a block alone.** A query, a simulation or a check of a
   pending transaction returns an error. It does not stop the node.

Out of gas, contract errors and ordinary code panics are not machine failures.
Every node reaches them in the same way.

## Considered Options

- **Correct each `recover()` separately.** The code has many, and a contract or
  a Solidity `try/catch` can also handle the error. The next `recover()` that
  somebody adds would bring the problem back.
- **Stop on every unknown error.** This turns a bug that affects one transaction
  into one that can stop the whole chain.
- **Report the failure to the chain.** Other nodes cannot check a claim about
  one node's disk, and they already have the correct result. A validator that
  does not vote is a case that consensus handles.
- **Keep the behavior and rejoin from a snapshot.** The node loses its history
  since the snapshot, although its saved state was correct before the block.

## Consequences

- A repaired node continues from its own disk. It needs no snapshot.
- A validator with a broken disk misses blocks until the operator repairs it.
  It would also have stopped before this decision, one block later and with a
  wrong state.
- If validators with a third or more of the voting power have a machine failure
  at once, the chain waits for enough of them to return. None of them has saved
  a wrong result.
- A supervisor may restart the node again and again while the cause remains. The
  log must name the cause each time.
- Results on a healthy node do not change, so this needs no coordinated upgrade.
- When you add a `recover()`, or wrap an error in code that runs during a block,
  ask whether another node could get a different result. If so, record a machine
  failure.

The Wasm cache follows rule 1 when a node runs a contract, but not yet when it
stores a new one. That case and rules 2 to 5 describe the design for the changes
that [this issue](https://github.com/SaiDotFun/nibiru/issues/3404) tracks. The
status becomes `Implemented` when they land.
