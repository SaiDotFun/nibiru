# State Mappings From Go Stores to Contracts

This package reads the Go stores of bank, staking, slashing, distribution, gov
and tokenfactory at one height. It writes the storage records of the contracts
that replace them. Each mapper walks its store once in key order and passes
records to a `Sink` as it builds them. Memory grows with the number of
validators, denoms and proposals, not with the number of accounts. A key that
matches no prefix below is an error.

Keys follow cw-storage-plus: `Item` names are raw bytes, and `Map` keys
length-prefix the namespace and every part but the last. Values are JSON.
Integers are decimal strings, decimals are trimmed decimal strings, and times
are nanoseconds since the epoch. NIBI (`unibi`) amounts in x-bank are in
wei: `unibi * 10^12 + wei remainder`.

`Inventory()` returns the tables below from code.

## Bank

- `0x00 denom`: move to `supply`. Supply per denom.
- `0x01 denom`: move to `metadata`. Denom metadata.
- `0x02 len|addr|denom`: move to `balances`. Each unibi balance is joined
  with its wei remainder.
- `0x03 denom|0|len|addr`: check. Reverse index of holders.
- `0x04 denom`: move to `send_enabled`. Per-denom send flag.
- `0x05`: move to `params`.
- `0x0f bech32|0`: move to `balances`. Wei remainder below 10^12.

## Staking

- `0x11 len|valoper`: move to `last_powers`.
- `0x12`: move to `last_total_power`.
- `0x21 len|valoper`: move to `validators`.
- `0x22 len|consaddr`: check. Consensus address index.
- `0x23 power|len|^valoper`: check. Power index.
- `0x31 len|del|len|val`: move to `delegations`.
- `0x32 len|del|len|val`: move to `unbondings`.
- `0x33`: check. Unbondings by validator.
- `0x34 len|del|len|src|len|dst`: move to `redelegations`.
- `0x35` and `0x36`: check. Redelegations by source and by destination.
- `0x37`: move to `last_unbonding_id`.
- `0x38 id` and `0x39 id`: check. Unbonding id index and type.
- `0x41 time`: move to `unbonding_queue`.
- `0x42 time`: move to `redelegation_queue`.
- `0x43 len|time|height`: move to `validator_queue`.
- `0x50 height`: drop. Historical info is read only by IBC light clients.
- `0x51`: move to `params`.
- `0x61`: move to `validator_updates`.

## Slashing

- `0x00`: move to `params`.
- `0x01 len|consaddr`: move to `signing_infos`.
- `0x02 len|consaddr|index LE`: move to `missed_chunks`. Slots are packed
  into 1024-bit chunks. Slot i sits in chunk i/1024, at byte (i%1024)/8,
  mask 1<<(i%8). All-zero chunks are omitted.
- `0x03 len|consaddr`: move to `pubkeys`.

## Distribution

- `0x00`: move to `fee_pool`.
- `0x01`: move to `previous_proposer`.
- `0x02 len|val`: move to `outstanding`.
- `0x03 len|del`: move to `withdraw_addrs`.
- `0x04 len|val|len|del`: move to `starting_infos`.
- `0x05 len|val|period LE`: move to `historical_rewards`.
- `0x06 len|val`: move to `current_rewards`.
- `0x07 len|val`: move to `commission`.
- `0x08 len|val|height|period`: move to `slash_events`.
- `0x09`: move to `params`.

## Gov

- `0x00 id`: move to `proposals`. Messages stay as protobuf `Any`.
- `0x01 time|id`: move to `active_queue`.
- `0x02 time|id`: move to `inactive_queue`.
- `0x03`: move to `next_proposal_id`.
- `0x04 id`: check. Voting-period marker.
- `0x10 id|len|addr`: move to `deposits`.
- `0x20 id|len|addr`: move to `votes`.
- `0x30`: move to `params`.

## Tokenfactory

- `0x01 denom|0`: move to `denoms`.
- `0x02 creator|0`: check. Creator set.
- `0x03`: move to `params`.
- `0x04 denom|0`: move to `denoms`, joined as the admin.
- `0x05 creator|0|denom|0`: check. Creator index.

## Conservation Checks

- For every denom, balances add up to supply.
- Delegation shares add up to each validator's shares.
- Last powers add up to the last total power.
- The bonded pool holds the tokens of bonded validators.
- The not-bonded pool holds the tokens of other validators plus unbonding
  balances.
- Missed slots match each validator's missed counter.
- Commission never exceeds outstanding rewards.
- Historical reference counts match the records that hold them.
- The distribution account holds the truncated outstanding rewards plus the
  community pool.
- The deposits of each proposal add up to its total deposit.
- The gov account holds exactly the stored deposits.
