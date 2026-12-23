# x-bank

System contract for balances, supply, denom metadata, send restrictions and
18-decimal NIBI. It follows the rules of the Go module `x/bank`. Nothing
registers or activates it yet.

## Who May Call It

- **The host** calls `sudo` for everything that moves an ordinary account's
  coins: signed sends, fees, funds attached to contract calls, delegations and
  EVM balance changes. The host has checked the signature. It also passes
  `locked`, the coins a vesting account may not spend, because account records
  are host state.
- **Named minters** call `execute` to mint, to burn their own coins, and to set
  metadata for the denoms in their grant. The sender must be the account in
  the grant.
- **The authority** calls `execute` to change send restrictions.

There is no `execute` message for a user transfer. The contract cannot see
vesting locks, so such a message would let a vesting account spend them.

[`src/msg.rs`](src/msg.rs) documents every message.

## Storage

Balances, supply, metadata, holder records and wei remainders have the keys
and values of the Go bank store, so an upgrade copies them. A balance is at

```text
0x02 | address length, one byte | address | denom
```

and holds decimal text. [`src/state.rs`](src/state.rs) lists the rest.

Store calls for one coin, when both accounts already hold it:

| Operation                   | Reads | Writes |
|-----------------------------|-------|--------|
| Fee or protocol transfer    | 2     | 2      |
| User send or attached funds | 3     | 2      |

The third read is the `policy` record. It holds the send restrictions and the
blocked addresses together.

## NIBI in Wei

One unibi is 10^12 wei. The balance record holds whole unibi and a second
record holds the rest, always below 10^12. `change_wei` carries and borrows
between them. Bank supply counts only minted and burned unibi, so the contract
also stores `net_wei`, the wei that `change_wei` added minus what it removed:

```text
sum(unibi) * 10^12 + sum(wei) = supply * 10^12 + net_wei
```

## What the Host Must Do

- Publish the contract's events without the `wasm-` prefix. Names, attributes
  and order match the Go module, with one exception: the `wei_change` event of
  a delegation names the pool's address, where Go prints its account record.
- Create the account of a recipient that has none.
- Drop the writes of a failed call.

## Tests

```bash
cargo test -p x-bank
```

`random_operations_conserve_supply` compares the contract with a model after
every operation. `matches_the_go_keeper` replays operations that ran on the Go
keeper and requires the same results, events and raw records. To regenerate
its vectors:

```bash
X_BANK_WRITE_VECTORS=1 go test ./wasm-contracts/x-bank/testdata
```
