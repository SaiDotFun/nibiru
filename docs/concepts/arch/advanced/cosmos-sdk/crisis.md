---
sidebar_position: 1
---

# `x/crisis` (Removed)

An invariant is a rule that valid state must satisfy. For example, the
bank checks that the sum of account balances for each denomination
equals the recorded supply.

Before v3.0.0, the crisis module checked registered invariants during
genesis by default. Operators could also enable periodic checks at the
end of a block. A failed check there could stop a node. A transaction
could request a single check with `MsgVerifyInvariant`. During transaction
execution, BaseApp can recover a panic and report a failed transaction.

The v3.0.0 node removes these three ways to run checks. A zero-height
export still checks all registered invariants before resetting heights.
The node can decode historical crisis messages in protobuf and Amino.
