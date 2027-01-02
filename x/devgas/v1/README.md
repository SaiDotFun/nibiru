# Historical devgas messages

The retirement upgrade detaches the store. The remaining types decode old
transactions, their responses, events and governance proposals. In particular,
`MsgUpdateParams` imports `ModuleParams` from the genesis schema. Keep the
original type URLs, field numbers and Amino names.

There is no runnable devgas module here. Use the matching historical binary
for a database that still needs the v2.25 fee-share cleanup.
