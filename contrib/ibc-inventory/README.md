# IBC Retirement Inventory

This standalone command checks local IBC exposure before retirement. It runs
from the repository with `go run` and is separate from the `nibid` binary.

Run the inventory from the repository root against a saved Nibiru genesis
export at a known committed block height. For the synthetic fixture at block 123:

```sh
go run ./contrib/ibc-inventory -height 123 < contrib/ibc-inventory/testdata/genesis.json
```

A Nibiru export at block H writes `initial_height` as H+1. The tool checks
that relationship and requires the transfer traces, IBC channels and packet
commitments, and bank balances arrays. Use the complete arrays from one export.
An empty array records an empty set. The tool reads the file through stdin and
requires no node connection.

The command emits one JSON line with the chain ID and committed height.

- `denom_traces` lists the transfer module's local denom traces. For vouchers,
  `bank_supply` is the exported bank supply in base units. A complete supply
  array with no entry for a voucher yields `"0"`. An absent or null supply array
  yields `null`.
- `escrow_accounts` lists the derived ICS-20 account for each local channel on
  the transfer module's port, including closed channels. Balances come from
  `bank.balances` and use whole bank base units. An empty balance list means the
  export shows no whole bank coins at that address. It says nothing about how
  the account received those coins.
- `packet_commitments` lists commitments still in the local sender's store
  across all ports. Each row gives the source port, source channel, sequence,
  and commitment hash. A commitment can persist after the remote chain receives
  a packet. The export gives no remote delivery result, counterparty escrow,
  or refund evidence.

Traces sort by denom, escrow accounts by port and channel, and commitments by
port, channel, and numeric sequence. Heights, sequences, and amounts are JSON
strings to preserve integer precision. The fixture is synthetic and records
no live chain state.
