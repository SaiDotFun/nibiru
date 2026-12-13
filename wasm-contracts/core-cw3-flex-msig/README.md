# CW3 Flexible Multisig

This smart contract builds on [cw3-fixed-multisig](../cw3-fixed-multisig) with a more
powerful implementation of the [cw3 spec](https://github.com/CosmWasm/cw-plus/tree/v1.1.2/packages/cw3).
It is a multisig contract that is backed by a
[cw4 (group)](https://github.com/CosmWasm/cw-plus/tree/v1.1.2/packages/cw4) contract, which independently
maintains the voter set.

This provides several advantages:

* You can create two different multisigs with different voting thresholds
  backed by the same group. Thus, you can have a 50% vote, and a 67% vote
  that always use the same voter set, but can take other actions.
* In addition to the dynamic voting set, the main difference with the native
  Cosmos SDK multisig, is that it aggregates the signatures on chain, with
  visible proposals (like `x/gov` in the Cosmos SDK), rather than requiring
  signers to share signatures off chain.
* TODO: It allows dynamic multisig groups. Since the group can change,
  we can set one of the multisigs as the admin of the group contract,
  and the

## Usage Guide: CW3 Flex Multisig

This contract is a multisig contract that is backed by a cw4 (group) contract, which independently maintains the voter set.

### Instantiate

Omit `reject_threshold` for an absolute-count vote to use the same weight for
yes and no. Supply an absolute no weight for either percentage threshold.
The group address must point to a CW4 contract, and its total weight must
cover both absolute thresholds.

Absolute count with a yes and no threshold of 2.

```json
{
  "group_addr": "group0001",
  "threshold": {"absolute_count": {"weight": 2}},
  "max_voting_period": {"time": 3600}
}
```

Absolute percentage with a 50% yes threshold and a no threshold of 2.

```json
{
  "group_addr": "group0001",
  "threshold": {"absolute_percentage": {"percentage": "0.5"}},
  "reject_threshold": 2,
  "max_voting_period": {"time": 3600}
}
```

Threshold and quorum with a 50% yes threshold, 20% quorum, and a no
threshold of 2.

```json
{
  "group_addr": "group0001",
  "threshold": {"threshold_quorum": {"threshold": "0.5", "quorum": "0.2"}},
  "reject_threshold": 2,
  "max_voting_period": {"time": 3600}
}
```

### Execute

- **Propose** creates a message to be executed by the multisig. It can be executed by anyone.

```js
{
  "propose": {
    "title": "My proposal",
    "description": "This is a proposal",
    "msgs": [
      {
        "bank": {
          "send": {
            "from_address": "cosmos1...",
            "to_address": "cosmos1...",
            "amount": [{ "denom": "uusd", "amount": "1000000" }]
          }
        }
      }
    ],
    "latest": {
      "at_height": 123456
    }
  }
}
```

- **Vote** adds or replaces a ballot using the sender's current positive CW4 weight. Each saved ballot keeps its weight until its voter replaces it. Before expiry, a voter can choose any vote. After expiry, a voter can cast or change to no while the proposal is Passed.

```js
{
  "vote": {
    "proposal_id": 1,
    "vote": "yes"
  }
}
```

- **Execute** executes a passed proposal. The current executor policy determines who can call it. `member` requires current CW4 membership.

```js
{
  "execute": {
    "proposal_id": 1
  }
}
```

- **Close** closes an expired proposal. It can be executed by anyone.

```js
{
  "close": {
    "proposal_id": 1
  }
}
```

- **ClaimRefund** pays a pending rejection refund to the original proposer.
  Anyone can call it after rejection. A failed claim can be submitted again.

```json
{"claim_refund": {"proposal_id": 1}}
```

- **UpdateConfig** changes config through a passed proposal that calls this
  contract. Each field is optional. Thresholds are absolute weights. Set
  `executor` or `proposal_deposit` to `null` to clear it. A config
  change must leave positive voting weight, both thresholds reachable,
  and any fixed executor in the group. The minimum voting period is
  3,600 seconds for time-based clocks or 1,800 blocks for height-based
  clocks. A registered CW4 hook applies the same checks to membership changes.

```json
{"update_config":{"threshold":3,"reject_threshold":3,"executor":"member"}}
```

- **Repropose** starts a fresh vote on a proposal that expired without passing
  or was closed for expiry. Send `{"repropose":{"proposal_id":1}}` from
  a current member. The new proposal starts without ballots and uses the
  current voting period and deposit. It references the same messages.
  Follow `restarts` on the new state and `restarted_as` on the old state.
  Each expired proposal can be restarted once.

### Query

- **RejectThreshold** returns the absolute no weight required to reject a proposal.

```json
{"reject_threshold": {}}
```

- **Threshold** returns the current threshold necessary for a proposal to be executed.

```js
{
  "threshold": {}
}
```

- **Proposal** returns the ID, effective status, and state record. Use `proposal_body` to load its messages.

```js
{
  "proposal": {
    "proposal_id": 1
  }
}
```

`{"proposal_body":{"proposal_id":1}}` returns `{"msgs":[...]}`.

- **ListProposals** lists proposals with optional pagination. `start_after` specifies the ID after which to start listing, and `limit` sets the page size (10 by default, 50 at most). The response also includes `proposal_count`. Both listing queries return state records without messages. In the chain-app test, a 50-record page with about 1.2 KB per item uses 414,000 of the 3,000,000 smart-query gas budget.

```js
{
  "list_proposals": {
    "start_after": 1,
    "limit": 10
  }
}
```

- **ReverseProposals** lists proposals in reverse order with optional pagination. `start_before` specifies the ID before which to start listing in reverse, and `limit` sets the page size (10 by default, 50 at most). The response also includes `proposal_count`. Both listing queries return state records without messages. In the chain-app test, a 50-record page with about 1.2 KB per item uses 414,000 of the 3,000,000 smart-query gas budget.

```js
{
  "reverse_proposals": {
    "start_before": 10,
    "limit": 10
  }
}
```

- **Vote** retrieves the vote details for a given proposal ID and voter address.

```js
{
  "vote": {
    "proposal_id": 1,
    "voter": "cosmos1..."
  }
}
```

- **ListVotes** lists votes for a given proposal, with optional pagination. `start_after` specifies the address after which to start listing votes, and `limit` sets the maximum number of votes to return.

```js
{
  "list_votes": {
    "proposal_id": 1,
    "start_after": "cosmos1...",
    "limit": 10
  }
}
```

- **Voter** fetches details about a specific voter by their address.

```js
{
  "voter": {
    "address": "cosmos1..."
  }
}
```

- **ListVoters** lists voters with optional pagination. `start_after` specifies the address after which to start listing voters, and `limit` sets the maximum number of voters to return.

```js
{
  "list_voters": {
    "start_after": "cosmos1...",
    "limit": 10
  }
}
```

- **Config** retrieves the current configuration of the system.

```js
{
  "config": {}
}
```

## Proposal Storage and Migration

`config` includes the absolute `reject_threshold`. `proposal_count` is
the latest ID. `open_ids` contains converted and new IDs without a final
outcome. Use `proposals_v2_state` with the proposal ID, then
`proposals_v2_body` with the state's `body_id` to fetch its messages. Both
map keys have a two-byte, big-endian namespace length, the namespace bytes,
and the eight-byte, big-endian ID. Values are JSON.

Descriptions supplied to `propose` can be up to 4,096 UTF-8 bytes. Legacy
proposals retain their full descriptions and creation heights. Their
creation time is `null` because the old record did not store it.

Migrate to 3.0.0 from 1.0.1 or 2.1.0 with `{"reject_threshold":3}`, using the
appropriate no weight. Any account can then send
`{"migrate_proposals":{"limit":10}}` until the raw `migration_cursor`
exceeds `proposal_count`. Limits above 50 are capped. Smaller limits
can help when a batch contains large legacy bodies. Smart queries read
either layout while conversion is active. Large legacy pages may still
need smaller limits until conversion finishes.

## Operating Rules

- Before lowering either threshold, finish conversion with message
  `migrate_proposals`. Read item `open_ids` and look up each ID in map
  `proposals_v2_state`, or page through query `list_proposals`. Use message
  `close` on each record with `final_outcome` equal to `null`, an elapsed
  expiry, and a status other than `passed`. Evaluate status under the old
  config and recheck before executing the decrease.
- When changing members and config in one proposal, lower thresholds before
  removing the members needed to meet them. Add members before raising
  thresholds that require their weight. The CW4 hook checks both thresholds
  and the executor after each member change.

[ADR 11](../../spec/11-cw3-flex-multisig-v3.md) gives the runbooks and examples.

## Concepts

### Instantiation

The first step to create such a multisig is to instantiate a cw4 contract
with the desired member set. For now, this only is supported by
[cw4-group](../cw4-group), but we will add a token-weighted group contract
(TODO).

If you create a `cw4-group` contract and want a multisig to be able
to modify its own group, do the following in multiple transactions:

  * instantiate cw4-group, with your personal key as admin
  * instantiate a multisig pointing to the group
  * `AddHook{multisig}` on the group contract
  * `UpdateAdmin{multisig}` on the group contract

This is the current practice to create such circular dependencies,
and depends on an external driver (hard to impossible to script such a
self-deploying contract on-chain). (TODO: document better).

When creating the multisig, set the yes threshold and the maximum voting
period. Field `reject_threshold` sets the absolute no weight. It defaults to
the yes weight for an absolute-count threshold. Supply it explicitly for a
percentage or quorum threshold.

### Execution Process

First, a registered voter must submit a proposal. This also includes the
first "Yes" vote on the proposal by the proposer. The proposer can set
an expiration time for the voting process, or it defaults to the limit
provided when creating the contract (so proposals can be closed after several
days).

The current absolute yes and no thresholds apply to proposals without a
final outcome. Replacing a vote can move a proposal between Open and
Passed. If both thresholds are met, the proposal is Passed. No votes
can still retire an expired Passed proposal once they take the yes tally
below its current threshold. Executed and Rejected outcomes are permanent.

Changing a member's weight or removing a member leaves ballots they already
cast at the original weight. A new member can vote on an open proposal.
Existing percentage and quorum configurations keep their original
per-proposal denominators. A threshold supplied to `update_config` is an
absolute weight.

An expired, unpassed proposal can be closed by anyone. Closing records the
final Rejected outcome and makes any refundable deposit available through
`claim_refund`. A smart query shows `expired` before close on new proposals.
Migrated legacy proposals retain the historical `rejected` view of expiry.

Executing a passed proposal sends its stored messages as the multisig.
If any message fails, the entire execution rolls back and the caller can
retry.

## Building and Testing this contract

You will need Rust 1.44.1+ with `wasm32-unknown-unknown` target installed.

You can run unit tests on this via:

`cargo test`

Once you are happy with the content, you can compile it to wasm via:

```
RUSTFLAGS='-C link-arg=-s' cargo wasm
cp ../../target/wasm32-unknown-unknown/release/cw3_flex_multisig.wasm .
ls -l cw3_flex_multisig.wasm
sha256sum cw3_flex_multisig.wasm
```

Or for a production-ready (optimized) build, run a build command in
the repository root: https://github.com/CosmWasm/cw-plus#compiling.
