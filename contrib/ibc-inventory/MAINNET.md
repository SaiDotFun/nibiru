# What Must Be Settled Before IBC Is Removed

Read-only queries against the public Nibiru LCD and RPC on 2026-12-23, at
`cataclysm-1` height 53051544. Rerun them before the upgrade proposal; the
numbers change with every transfer.

## Escrowed Native Assets

ICS-20 escrow accounts hold the tokens that back vouchers on other chains.
After the upgrade no module can release them, so a voucher on the other chain
can no longer be redeemed on Nibiru. Amounts are in base units.

- `transfer/channel-0` (Osmosis), `nibi1a53udazy8ayufvy0s434pfwjcedzqv34pfxuza`:
  7977759358320 unibi (about 7.98 million NIBI), 279144623456 of
  `tf/nibi1lp28…/utestate`, 42618727 of `tf/nibi1udqq…/ampNIBI`.
- `transfer/channel-1` (Axelar), `nibi1kq2rzz6fq2q7fsu75a9g7cpzjeanmk68lqpxj8`:
  633571863 unibi, 9103250000 utestate.
- `transfer/channel-2` (Noble), `nibi12k2pyuylm9t7ugdvz67h9pg4gmmvhn5vgrptc8`:
  849364393 unibi, 15739000000 utestate.
- `transfer/channel-3` (Archway), `nibi1krtrt5dvhnw5j46ljgah7q5f9pm3vvak5x90ms`:
  266906977 unibi, 4234812500 utestate, 2000 of the Noble USDC voucher.

Governance decides one of these for each account, and the upgrade handler
carries it out:

1. Stop new outbound transfers with a governance parameter change on the
   running chain: transfer `send_enabled` false, `receive_enabled` left true
   (today both are true). Vouchers can still come home; no new NIBI leaves.
2. Announce a deadline for holders on Osmosis, Axelar, Noble and Archway to
   send their vouchers back to Nibiru, while the channels still work.
3. After the deadline, either leave the remaining escrow where it is (locked
   forever) or move it to a named account in the upgrade handler.

## Vouchers Held on Nibiru

These `ibc/` balances stay in bank exactly as they are. The upgrade does not
touch them, but no one can send them back to their origin chain afterwards.

- Noble USDC `ibc/F082B65C…E349` (`transfer/channel-2/uusdc`): 5478236017.
- Osmosis USDC routes `ibc/7FBDBEEE…E911` and `ibc/F5FABF52…72A4`: 51553997
  and 6665825.
- OSMO `ibc/ED07A339…8518`: 52375039.
- Archway ARCH `ibc/F2945055…1D74`: 2200000000000000.
- Smaller supplies: `wei` via Osmosis 592755570629452235, AXL 57218, Axelar
  USDC 10000, round-tripped NIBI 100000, round-tripped utestate 1500000000,
  NTRN 0.

Before the deadline, holders, starting with the Noble USDC holders, should
send these vouchers home. Exchanges and apps that list them need to be told.

## Open Channels and Light Clients

All 10 channels are `STATE_OPEN`. Only two clients are still active:

- `connection-0`, `07-tendermint-0`, osmosis-1: Active.
- `connection-2`, `07-tendermint-2`, noble-1: Active.
- Expired: axelar-dojo-1, archway-1 (2 clients), neutron-1 (3 used by
  channels), astrovault-poc-1, astrovault-extract-nibiru-1.

Expired clients cannot carry packets, so vouchers that came over Axelar,
Archway and Neutron can only come home if governance first recovers those
clients. Without a recovery, treat them as unredeemable when announcing the
deadline.

## Packets Still in Flight

Packet commitments that Nibiru sent and never cleared:

- `transfer/channel-0` (Osmosis): 19. Relayers should time out or acknowledge
  these before the upgrade so their senders get refunds from escrow.
- `wasm.nibi1uyluh…/channel-5`: 83; `channel-6`: 2; `channel-7`: 2. These sit
  on expired Neutron clients and belong to the `astrovault-ibc-operator`
  contract (code 215). They cannot be cleared without a client recovery.

## Relayers and Operators

- IBC transactions were still frequent: the latest `MsgTransfer` was at
  height 52992235, `MsgUpdateClient` at 52897122 and `MsgRecvPacket` at
  52709639. Relayer operators for the Osmosis and Noble paths need the
  deadline and should stop relaying at the upgrade height.
- The Osmosis and Noble sides keep their own client and channel state. They
  can freeze or close it after Nibiru stops.
- The contract `nibi1uyluh28s3hn6wkkw2zqp0mp9nucz29eh6rvhn0702qvdfe0jj3ks656e23`
  (`astrovault-ibc-operator`) owns IBC ports. Its admin should migrate it to
  code without IBC entry points, or accept that its IBC calls will fail.
- No interchain-account channel exists and the 08-wasm client store holds no
  code, so ICA and 08-wasm need no settlement.

## How to Repeat the Queries

LCD endpoints used: `/ibc/core/channel/v1/channels`,
`/ibc/core/connection/v1/connections/{id}`,
`/ibc/core/client/v1/client_status/{id}`,
`/ibc/apps/transfer/v1/channels/{ch}/ports/transfer/escrow_address`,
`/cosmos/bank/v1beta1/balances/{addr}`,
`/ibc/apps/transfer/v1/denom_traces`, `/cosmos/bank/v1beta1/supply`,
`/ibc/core/channel/v1/channels/{ch}/ports/{port}/packet_commitments`.
RPC `tx_search` on `message.action` gives the latest heights. The public tx
index starts near height 32.1 million, so it shows no earlier history.

For an exact snapshot, export state at a height and run
`go run ./contrib/ibc-inventory -height H < genesis.json` (see README.md).
