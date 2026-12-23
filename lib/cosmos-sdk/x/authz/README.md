# authz

Nibiru removed the authz module: there is no keeper, store, module, or CLI.

This package keeps the protobuf types and codec so transactions in old blocks
still decode. The app routes `MsgGrant`, `MsgRevoke` and `MsgExec` to
`DisabledServer`, which rejects them, and the grant queries return empty
results. The empty `authz` store is deleted by the guarded store retirement in
`app/upgrades/retirement.go`.
