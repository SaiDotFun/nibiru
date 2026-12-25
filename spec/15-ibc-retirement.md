# Why Retire IBC in a Separate Upgrade?

**Proposed decision.** Give Inter-Blockchain Communication (IBC) its own
cutoff decision and upgrade. The unused `feeibc` store belonged to
fee middleware that the app has already removed. Transfers and other IBC applications use separate stores.
This proposal sets no cutoff height and authorizes no release of funds.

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

## What an Outstanding Packet Means

A *packet commitment* is a hash the sending chain stores when it sends a
packet. A *relayer* carries packets and proofs between chains. The sender
[removes the commitment][packet] when it processes a valid acknowledgement
or [completes a timeout][timeout].

Suppose Osmosis issued Alice's 100 vouchers, but the relayer stopped before
bringing back the success acknowledgement. Nibiru still has a commitment.
Refunding Alice on that evidence alone would leave 100 vouchers without
backing. The correct next action is to relay the acknowledgement. For a
failed transfer, the refund path instead needs an error acknowledgement
or a valid timeout proof. Elapsed time alone cannot establish nonreceipt.

## What to Establish Before Cutoff

1. **Check the export.** Use a single committed height for the
   [inventory][inventory]. Record channel identifiers, escrow balances,
   voucher denominations and their paths, supply, and packet commitments
   across all ports. Preserve the original export. Verify that export,
   genesis validation, and reimport keep real connections and recreate the
   [local connection][connection] exactly once.
2. **Provide a return window.** Publish affected routes and a proposed end
   height. Specify how to limit new exposure while keeping returns and
   acknowledgements possible. Check both directions against counterparty
   records. A local export alone cannot tell who holds a remote voucher.
3. **Decide what remains unresolved.** Record each outstanding packet by
   source port, channel, and sequence. Preserve evidence of receipts,
   acknowledgements, timeouts, and missing data. Obtain explicit approval
   for the cutoff and residual balances. Repeat the inventory at the last
   committed height before removal to capture activity during the window.

## Rehearse the Upgrade

Trace the [application dependencies](../app/keepers.go) before unmounting
stores. Interchain accounts let one chain control an account on another.
Light clients verify counterparty state. The capability keeper tracks who
can use ports and channels, and the Wasm module holds a scope of its own.
[Wasm startup](../app/wasm_startup.go) also reads pinned IBC client code.
Remove those dependencies before retiring their stores.

Apply the [store retirement checks](./12-module-retirement.md) with and
without the old fee store. Verify that protected addresses stay blocked,
escrow and local voucher balances survive, and supplies match the cutoff
inventory. Test that ordinary Wasm contracts still run and unsupported IBC
requests fail explicitly. Compare the next application hash after restart,
snapshot restore, and state sync with a node that continued through the
upgrade. Keep the evidence with the [retirement issue][issue].

[transfer]: ../lib/ibc-go/modules/apps/transfer/keeper/relay.go
[packet]: ../lib/ibc-go/modules/core/04-channel/keeper/packet.go
[timeout]: ../lib/ibc-go/modules/core/04-channel/keeper/timeout.go
[connection]: ../lib/ibc-go/modules/core/03-connection/genesis.go
[inventory]: https://github.com/SaiDotFun/nibiru/blob/3f0eada0c7106b198d95c664ab508b674ef3c480/contrib/ibc-inventory/README.md
[issue]: https://github.com/SaiDotFun/nibiru/issues/3281
