# State Mappings From Go Stores to Contracts

This package reads the Go stores of bank, staking, slashing, distribution,
gov, tokenfactory and evidence at one height. It writes the storage records
of the contracts that replace them, in the layouts each contract publishes in
`src/state.rs`. Each mapper walks its store once in key order and passes
records to a `Sink` as it builds them. m2's activation helper writes them
into the contract (strategist decision D9). Mapper memory grows with the
number of validators, denoms and proposals, not with the number of accounts.
A key that matches no prefix below is an error.

Actions:

- **copy**: same key, same bytes.
- **move**: a new record at the named target.
- **check**: verified against the primary record, not written.
- **keep**: stays in the host store.
- **drop**: not carried over.

`Inventory()` returns the same tables from code.

## Bank (x-bank, m14)

- `0x00 denom` supply: copy.
- `0x01 denom` metadata: copy.
- `0x02 len|addr|denom` balance: copy. Legacy `Coin` values are rewritten as
  decimal text.
- `0x03 denom|0|len|addr` holder index: copy. Must match a balance.
- `0x04 denom` send flag: move to `policy`.
- `0x05` params: move to `policy`.
- `0x0f bech32|0` wei below one unibi: copy.
- `policy` also holds the gov authority and the blocked addresses that the
  caller passes in.
- `net_wei` = unibi balances × 10^12 + wei remainders − unibi supply ×
  10^12. Supply counts the unibi behind the remainders, so this is the
  EVM's `NetWeiBlockDelta`: zero while the EVM balances (0 on mainnet).

## Staking (x-staking, m8)

- Copied unchanged: `0x11`, `0x12`, `0x21` to `0x23`, `0x31` to `0x37`,
  `0x41` to `0x43` and `0x51`.
- `0x38` unbonding id index: check. x-staking has no reader for it.
  `CancelUnbondingDelegation` removes an entry but not its index, so an
  index entry may point at a missing record (counted, 3,013 on mainnet).
- `0x41` unbonding queue: the same cancel leaves its pair; Go's EndBlocker
  skips it at maturity. Counted and copied as is.
- `0x39` unbonding id type: drop. Go deletes only the index when an
  unbonding completes, so type records outlive it.
- `0x50 height` historical info, height as decimal text: keep. The EVM's
  BLOCKHASH reads it (D10).
- `0x61` last validator updates: drop. They have already gone to consensus.
- Records with an unbonding hold are rejected.

## Slashing (x-slashing, m10)

- `0x00` params: move to `params`. `authority` is the gov address.
- `0x01 len|consaddr`: move to `info`, keyed by the raw 20-byte address.
- `0x02 len|consaddr|index LE`: move to `chunks`, keyed by (address, u32
  chunk). Each chunk is 32 raw bytes. Slot i is bit i%8 of byte (i%256)/8 in
  chunk i/256. Chunks without misses are omitted.
- `0x03` public keys: drop. x-staking's validators hold the consensus key.

## Distribution (x-distribution, m11)

- `0x00` fee pool: move to `pool`.
- `0x01` previous proposer: drop.
- `0x02`, `0x06` and `0x07` (outstanding, current, commission): move to
  `v`, one record per validator.
- `0x03` withdraw address: move to `w`, as a bech32 string (`AccAddr`).
- `0x04` starting info: move to `d`, keyed by (validator, delegator).
- `0x05` historical rewards: move to `h`, keyed by (validator, period).
- `0x08` slash events: move to `s`, keyed by (validator, height, period).
- `0x09` params: move to `params`. `config` holds the gov authority, the
  module account and the bond denom.

## Gov (x-gov, m12 and m13)

Every record is copied unchanged. x-gov imports the raw Go records through
`ImportMsg::Records`.

## Tokenfactory (x-tokenfactory, m7)

- `0x01` denom: check. The denom text holds its creator.
- `0x02` creator set: check.
- `0x03` params: move to `params`. `authority` is the gov address.
- `0x04` admin: move to `admins`, keyed by full denom. An empty admin means
  nobody.
- `0x05` creator index: check.

## Evidence (into x-slashing, m10)

- `0x00` hash: move to `evidence`, keyed by the same hash, as
  `{consensus_address (raw), height, time_ns, power}`. x-slashing hashes
  the record itself (SHA-256 of the protobuf `Equivocation`), so the type
  must be `Equivocation`, the key must equal its hash, and the bech32
  consensus address must round-trip. Activate `EvidenceRecords` with
  `SlashingRecords` into the same contract.

## Conservation Checks

- For every denom but unibi, balances add up to supply; unibi gives
  `net_wei`.
- Delegation shares add up to each validator's shares.
- Last powers add up to the last total power.
- The bonded pool holds at least the tokens of bonded validators.
- The not-bonded pool holds at least the tokens of other validators plus
  unbonding balances.
- Set slots match each validator's missed counter.
- Commission never exceeds outstanding rewards.
- Historical reference counts match the records that hold them.
- The distribution account holds at least the truncated outstanding rewards
  plus the community pool.
- The deposits of each open proposal add up to its total deposit. Go
  deletes a finished proposal's deposits.
- The gov account holds at least the stored deposits.
- A module account holding more is reported in `Report.Surplus`, not an
  error: gov accepts bank sends, and EVM transfers skip the blocked list.

The pool and account checks span modules, so the per-module `Records`
functions cannot run them. `Verify(stores, blocked)` runs every mapper and
these checks without writing; call it before any `Activate`. It also
fails when bank's `net_wei` differs from the EVM's `NetWeiBlockDelta`
(evm namespace 8, absent means 0), which catches a wrong unibi balance.
Activation stores `net_wei` as computed and does not halt.

## Before an Upgrade

A failed check or an unknown key fails the upgrade, and the chain halts at
that height. The strict rules include zero balances, wei remainders outside
(0, 10^12), `send_enabled` still in bank params, historical reference counts
above 2, unbonding holds, and jailed validators in the power index. Run
`Verify` over a mainnet export before scheduling the upgrade.

Activation holds every imported record in the cache store until commit and
reads each one back. `TestBankActivationScale` with `M16_BANK_ACCOUNTS`
measured x-bank activation on homebox:

- 20,000 accounts: 40,007 records, 0.6 s, +39 MiB heap.
- 200,000 accounts: 400,007 records, 3.9 s, +380 MiB heap.
- 1,000,000 accounts: 2,000,007 records, 31 s, +2.4 GiB heap.

Measure at mainnet's account count before scheduling.

`TestMappingOverAppDB` maps a stopped node's data directory, opened
read-only (`M16_MAINNET_APPDB=<home>/data`). On a mainnet copy at height
52,536,008 every module mapped and reconciled in about 4 minutes:
1,637,257 bank records (66 MB), 81,513 staking, 3,913 slashing, 163,253
distribution, 42 gov and 13 tokenfactory.
