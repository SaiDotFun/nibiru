---
sidebar_position: 1
---

# `x/authz` (Removed)

Nibiru removed the authz module. `MsgGrant`, `MsgRevoke` and `MsgExec` fail,
and the grant queries return empty results. The protobuf types stay so that
old transactions decode.
