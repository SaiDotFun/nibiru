---
sidebar_position: 1
---

# `x/crisis` (Removed)

Nibiru removed the crisis module, so the chain no longer checks invariants
at the end of a block. `MsgVerifyInvariant` fails with "can't route
message". The protobuf types stay so that old transactions decode.
