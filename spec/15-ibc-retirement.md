# How Does the Node Retire IBC?

This candidate removes Inter-Blockchain Communication at the [v3.0.0
transition](./12-module-retirement.md). The binary no longer runs IBC
handlers. Replacing a running validator binary before the scheduled
upgrade would change consensus behavior. No height is set here.

The loader imports all 28 source stores. At the transition it detaches
`ibc`, `transfer`, `icahost`, `icacontroller`, `08-wasm` and `capability`
alongside the four stores already scheduled for removal. The two ICA
stores belong to a single module named `interchainaccounts`. The handler
removes that version record once. Only the obsolete fee middleware
store `feeibc` must be empty.

The [legacy codec](../app/ibclegacy/ibclegacy.go) preserves historical
transaction decoding and account data. New IBC messages cannot execute.
Wasm contracts can no longer send packets or query IBC state. Existing
bank balances, denominations and supply stay in the bank store. The
upgrade does not refund, redistribute or burn balances.

## Follow 100 NIBI Across a Channel

Suppose Alice sends 100 native NIBI to Osmosis over a direct IBC channel.
The [transfer module][transfer] moves 100 NIBI into the channel's *escrow*
account on Nibiru. Escrow is a bank balance held for a later return.
Osmosis receives the packet and issues a *voucher*, a token representing
the claim on those coins.

Alice sends 40 vouchers back along the same route. Osmosis burns the 40
vouchers and Nibiru releases 40 NIBI after verifying the return packet.
Assuming both transfers succeed and no other activity, 60 NIBI remain in
escrow and 60 vouchers remain on Osmosis.

Deleting the channel records leaves the 60 NIBI in the bank. It also removes
the route that normally redeems the 60 vouchers. Nibiru cannot erase the
vouchers on Osmosis. Treat residual escrow as locked. Any later claims
process needs its own decision on ownership evidence and duplicate payments.

## What to Verify

1. Load a pre-upgrade database with nonempty IBC stores. Verify that the
   application rejects an unscheduled change and that the committed plan
   detaches all six stores at the transition.
2. Compare bank balances and supply across the transition. Check that
   retired module addresses stay blocked and legacy transactions decode.
3. Compare the next application hash on a continuously running node,
   a restarted node and one restored from the upgraded snapshot. Repeat
   with the target network's state before release.

[transfer]: https://github.com/SaiDotFun/nibiru/blob/e2db3d4977e3d4fd9e5d35ad584bb7104ab8711c/lib/ibc-go/modules/apps/transfer/keeper/relay.go
