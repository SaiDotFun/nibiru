---
sidebar_position: 1
---

# `x/crisis` (Removed)

The v3.0.0 node removes the crisis module. A tx can no longer run
`MsgVerifyInvariant`. A zero-height export still checks all registered
invariants before changing state. Protobuf and Amino keep decoding old txs.
