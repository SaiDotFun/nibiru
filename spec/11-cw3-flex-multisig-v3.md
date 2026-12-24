# ADR 11. CW3 Flex Multisig 3.0: Split Proposal Storage and Self-Managed Config

- Code scope: CW3 Flex Multisig, CW4 membership hooks, Wasm migration, and proposal readers
- Source of truth: [proposal state](../wasm-contracts/core-cw3-flex-msig/src/state.rs), [contract entry points](../wasm-contracts/core-cw3-flex-msig/src/contract.rs), [message definitions](../wasm-contracts/core-cw3-flex-msig/src/msg.rs), [chain-app migration test](../app/upgrades/cw3_migration_test.go), and [contract README](../wasm-contracts/core-cw3-flex-msig/README.md)

## Status

Implemented

Implementation PR. [SaiDotFun/nibiru#3028](https://github.com/SaiDotFun/nibiru/pull/3028),
released as tag `wasm-contracts/core-cw3-flex-msig/v3.0.0`.

Mainnet rollout on 2026-12-13, following [Decision 7](#7-migrate-each-multisig-once):

- Code 326, SHA-256 `cf062fddc996a7281c6fd7546647dbb799a28d2de4f7821333f7f41f29a79723`.
- UD Ops proposal 97 held its own batch. Treasury proposal 259 migrated the
  Treasury, granted UD Ops `wasm_deployer`, executed UD Ops proposal 97,
  revoked the role, and set up both hooks and executors in one
  transaction.
- Message `migrate_proposals` converted all 259 Treasury and 97 UD Ops
  proposals. Every `proposal`, `proposal_body`, and `list_votes` response
  read the same before and after conversion, except for the recorded final
  outcome.

CW3 Flex Multisig 3.0 separates vote state from the messages members approve.
It lets a multisig update its voting policy through a passed proposal and
move its history into the new layout in batches after migrating.

## Context

The Foundation Treasury and UD Ops run CW3 Flex 1.0.1 before this rollout.
That version stores each proposal, including its messages, in one JSON value.
The CosmWasm VM constant `MAX_LENGTH_DB_VALUE` caps each stored value at
128 KiB. Every vote rewrites the value. Storage writes cost 30 gas per byte
in addition to a flat charge. On mainnet, a vote on UD Ops proposal 84 cost
4,379,756 gas. The stored proposal was 125,463 bytes and held 401 messages.
[VM storage limit](../lib/cosmwasm-vm/src/imports.rs#L39) and
[storage gas schedule](../lib/cosmos-sdk/store/types/gas.go)

The default smart-query budget is 3 million gas. On legacy UD Ops,
query `reverse_proposals` succeeded for 12 records and ran out of gas on
13, even though the contract allowed up to 30. List queries read the
messages for each result. Raw reads through the Wasm precompile and
Multicall3 already worked. A batch reading the config, proposal count,
latest proposal, a ballot, CW4 membership data, and both contract versions
used about 110,000 gas. Reading all 259 Treasury records in one
`eth_call` used about 6.8 million gas and returned 563 KB.
[Default smart-query budget](../x/wasm/types/types.go#L20)

The Treasury is its own Wasm admin and administers its CW4 group. It can
replace its code or change its members by proposal. In 1.0.1 it has no
`update_config` message, and its CW4 group has no hook registered to
validate membership changes against the multisig policy. Losing enough
signing weight can leave the multisig unable to pass its own recovery
proposal. Chain governance is the recovery path. The v2.14 upgrade used
that path to transfer the CW4 admin to the Treasury CW3 after the old
signer keys were lost. [v2.14 upgrade handler](../app/upgrades/v2_14_0.go)

## Decision

Use CW3 Flex 3.0 for the Treasury and UD Ops. Store immutable messages
separately from proposal state and migrate existing records incrementally.
Let passed self-calls change config, guard CW4 updates with a hook, and
evaluate proposals against live policy while preserving cast ballots and
final outcomes. Each multisig migrates directly from 1.0.1 in one signing round.

### 1. Split Proposal State From the Body

- **Problem.** Votes and list queries pay for message bytes they do not use.
- **Rule.** Map `proposals_v2_state` holds metadata, expiry, vote tallies,
  and inline ballots. Map `proposals_v2_body` holds the ordered messages
  and is written only when the body first enters the new layout. New
  descriptions supplied to message `propose` are capped at 4,096 UTF-8 bytes.
- **Why.** A vote updates the small record. A listing reads only that
  record. Multicall3 clients can read items `config`, `proposal_count`, and
  `open_ids`, then read state by ID and fetch the body by field `body_id`
  for details. Read the members through smart query `list_voters` or
  CW4 query `list_members` in the same batch.
- **Cost.** Clients fetch messages separately, and each body is still
  subject to the VM's per-value limit. Large batches continue to use
  several proposals when needed.

### 2. Convert History in Permissionless Steps

- **Problem.** Rewriting history inside the signed migration batch adds
  reads and writes proportional to the combined size of all old proposals.
- **Rule.** Entry point `migrate` updates CW2 and config and initializes the
  cursor. Any account can call message `migrate_proposals` to convert a
  bounded range. Smart queries prefer the new state key and fall back to the
  legacy record and ballots when that key is absent.
- **Why.** Operators control gas per conversion transaction. The
  contract saves the body and state and removes the legacy keys together,
  so readers can follow the same proposal ID throughout conversion.
- **Cost.** The contract supports two layouts during the transition.
  Raw clients either use the smart fallback or wait until the cursor
  passes the latest proposal ID.

### 3. Allow Self-Managed Config and Guard CW4 Changes

- **Problem.** Config changes require code migration, and a membership
  change can strand a multisig if the remaining weight cannot pass a fix.
- **Rule.** Message `update_config` accepts a call from the CW3's own
  address. A registered CW4 group calls message `member_changed_hook` after
  changing its membership. Both entry points validate the resulting pair
  of config and group state.
- **Why.** Config changes go through the same approval as other proposals.
  An error from the CW3 hook rolls back the CW4 update with the enclosing
  transaction.
- **Cost.** Operators must register the hook. When a proposal changes both
  members and config, the intermediate state must pass validation too.

The validation rules are:

1. Keep positive total voting weight and a reachable yes threshold.
2. Keep the absolute no threshold between one and total voting weight.
3. Keep the maximum voting period at least 3,600 seconds or 1,800 blocks,
   with an expiration that fits the selected clock.
4. Keep a fixed executor in the group. Policy `member` uses the current
   group, and positive total weight keeps at least one member eligible.

Message `update_config` can set both thresholds, the maximum voting period,
the executor, and the deposit policy. Omitted fields keep their values.
Explicit `null` clears the executor or deposit policy. Existing deposits
keep the terms recorded on their proposals.

### 4. Use Live Voting Rules and Keep Cast Ballots

- **Problem.** Membership snapshots exclude new voters and can let removed
  voters act on old proposals. Per-proposal thresholds keep old voting
  policies in force after a config change.
- **Rule.** Use the current config for nonfinal proposals and current
  positive CW4 weight for a vote. Store the weight on each ballot when cast.
  A replacement subtracts the old ballot's weight and adds the new ballot's
  current weight. Removal leaves the existing tally intact and prevents
  the removed member from casting or replacing a ballot.
- **Why.** A config change applies uniformly without rewriting proposals.
  Membership changes leave the vote tally alone. Any final outcome remains
  final regardless of later changes.
- **Cost.** An old approval can still count after a signer leaves. A live
  threshold decrease can also revive an expired proposal that has no final
  outcome. The threshold runbook addresses that case.

Evaluate status in this order:

1. Return a recorded `executed` or `rejected` outcome.
2. Return `passed` if the yes tally meets the current yes threshold.
3. Return `rejected` if the no tally meets the current no threshold.
4. Return `expired` if the voting period has ended, or `open` otherwise.

Yes wins when both thresholds are met. After expiry, a passed proposal
can receive a no vote, including a replacement of a yes ballot. Once the
yes tally is below threshold, the vote can finalize rejection through the
no threshold or expiry. Execution also checks the live status.

The retained-ballot rule has five practical cases:

1. Alice leaves after approving payouts. Her approvals still count, so
   replacing her on the roster does not add another required signature.
2. A key is stolen after it votes. The old ballot still counts after
   removal, whether it was yes on a bad proposal or no on a good one.
3. A member's weight rises from one to two. A ballot cast at weight one
   keeps that weight unless the member casts a replacement.
4. A proposal passed with Alice's vote and is still awaiting execution.
   Removing Alice leaves the proposal passed if its tally still meets the
   current threshold.
5. A membership change leaves stored tallies intact. Each status check uses
   the stored totals, without querying CW4 for every past voter.

For a stolen key, counter-vote on the affected proposals before removing
the member. If an unsafe proposal already meets the yes threshold, no votes
alone cannot overturn it. Uncompromised yes voters can replace their votes
to drop the tally below that threshold. Verify the final rejection, then
use CW4 message `update_members` to remove the compromised member.

### 5. Require a Current Member to Execute

- **Problem.** With the executor unset, any account can execute a passed
  proposal. Removing an account from the group does not change that policy.
- **Rule.** Set field `executor` to `member` on the Treasury and UD Ops.
  Check current CW4 membership at execution time.
- **Why.** The accounts that submit execution already act as group
  members. A removed member loses this authority even though their
  existing ballots still count.
- **Cost.** An automation key must remain in the CW4 group to execute.
  Policy `member` accepts a current member with zero voting weight.

### 6. Restart an Expired Proposal With the Same Body

- **Problem.** Copying the messages from an expired proposal into a fresh
  one adds work and can introduce a payload difference.
- **Rule.** A current member can call message `repropose` on an expired,
  unpassed proposal or one rejected by expiry. It allocates a new ID with
  a fresh voting period and zero ballots, then links the records in both
  directions. They resolve to the same field `body_id`.
- **Why.** Reviewers can trace the unchanged payload and vote again with
  current membership. The old ID remains in the history with its final
  outcome.
- **Cost.** The new ID needs a fresh vote and follows the current deposit
  policy. Each expired record can be restarted once. A legacy rejection
  needs enough evidence to attribute it to expiry.

### 7. Migrate Each Multisig Once

- **Problem.** An intermediate rollout of 2.1.0 costs a second signing
  round and does not deliver the new storage and config rules.
- **Rule.** A deployer uploads one artifact. UD Ops passes its own
  migration proposal. A Treasury proposal migrates the Treasury, grants
  UD Ops the deployment role for its migration, executes that migration,
  and revokes the role in the same transaction. Each multisig registers its
  hook and sets its executor in its own batch.
- **Why.** Both multisigs retain their addresses, admins, and funds.
  Later messages in the batch can use the migrated code, and a failed
  message rolls back the batch, including the temporary role change.
- **Cost.** Operators must coordinate the upload, the UD Ops vote, and the
  Treasury vote before execution. Proposal conversion continues afterwards.

### 8. Release the Contract as 3.0.0

- **Problem.** The proposal wire shape, raw storage, and vote evaluation all
  change. The contract changes infrequently, so consumers need a clear
  version boundary.
- **Rule.** Publish this implementation as CW3 Flex 3.0.0 and keep the
  companion fixed multisig crate at the same package version.
- **Why.** A major bump marks the client and operating changes together.
- **Cost.** Clients need a version-aware reader during rollout. The
  migration entry point supports 1.0.1 and 2.1.0.

## Detailed Design

### Storage Keys

Values are JSON. A map key starts with the two-byte big-endian namespace
length, followed by the namespace bytes and the eight-byte big-endian
proposal ID. Read a body using the state's body ID as the map suffix.

| Key | Type | Value |
| --- | --- | --- |
| `contract_info` | CW2 item | Contract name and version |
| `config` | Item | CW4 address, yes and no thresholds, voting period, executor, and deposit policy |
| `proposal_count` | Item | Latest allocated proposal ID |
| `open_ids` | Item | Sorted IDs in new storage without a final outcome |
| `proposals_v2_state[id]` | Map | Title, description, proposer, creation height and time, expiry, tallies, ballots, message count, outcome, body and restart links, and original deposit terms |
| `proposals_v2_body[body_id]` | Map | Object containing the ordered `msgs` array |
| `migration_cursor` | Item | Next legacy ID to scan |
| `legacy_migrated_at` | Item | Upgrade block used to interpret legacy expiry and refunds during conversion |
| `pending_refunds[id]` | Map | Marker for a refundable proposal deposit |

Legacy proposals preserve their creation height and use `null` for
creation time. A converted or new ID leaves item `open_ids` when it gets
a final outcome. Expiry alone does not remove an unfinalized record.

### Queries and Page Limits

- Query `proposal` returns `{id, status, state}` without messages.
  Query `proposal_body` resolves the body's ID and returns `{msgs}`.
- Queries `list_proposals` and `reverse_proposals` return
  `{proposals, proposal_count}` with the same state-only items. They
  default to 10 and cap at 50, using an exclusive proposal ID cursor.
- Query `list_votes` defaults to 10 and caps at 30, with an exclusive
  voter address cursor. Query `list_voters` forwards paging to CW4.
- During conversion, smart queries may still read large legacy records.
  Clients can request a smaller page. A legacy proposal whose deadline
  has expired without passing retains its historical `rejected` query
  status. Inspect field `final_outcome` to see whether rejection is final.

### Migration Sequence

```text
Wasm deployer -> upload 3.0.0 for Treasury and UD Ops
UD Ops vote -> pass [self-migrate, add CW4 hook, set executor to member]
Treasury vote -> pass and execute [self-migrate, grant UD Ops deployer,
                                   execute UD Ops migration, revoke role,
                                   add CW4 hook, set executor to member]
each migrate entry point -> update CW2 and config, set cursor to 1
any caller -> migrate_proposals until cursor > proposal_count
```

The migrate payload sets field `reject_threshold` to three for the
Treasury and two for UD Ops. Message `migrate_proposals` accepts a
positive limit and caps each call at 50 IDs. It skips IDs already
converted by a successful write, removes legacy proposal and ballot keys
with the conversion, and finalizes expired proposals that have not
passed. Use a smaller batch if the legacy bodies are large. The
mainnet state fixtures cover 344 proposals and 849 ballots.

### Runbook: Lowering a Threshold

1. Call message `migrate_proposals` until item `migration_cursor` exceeds
   item `proposal_count` for the affected multisig.
2. Read item `open_ids`, then look up each ID in map `proposals_v2_state`
   or with query `proposal`. For smart queries alone, page through query
   `list_proposals` and apply the same filters. For raw reads, compute
   status from the stored tallies, old config, and current block. Send
   message `close` for each record with `final_outcome` equal to `null`,
   an elapsed expiry, and a status other than `passed`. A smart query can
   show an expired legacy record with `created.time` equal to `null` as
   `rejected` before it has a final outcome.
3. Recheck and close any proposals that have since expired without passing,
   then execute the threshold decrease.

Example. A Treasury proposal received two yes votes when it needed three
and expired without being closed. Lowering the threshold to two lets the
proposal read as passed and become executable, even months later.
Ballots from removed members still count. Adding no votes alone cannot
stop execution while the yes tally meets the threshold. Closing the
proposal under the old policy records a final rejection before the decrease.

### Runbook: Changing Members and Config Together

When shrinking the group, lower any threshold that would become
unreachable before removing members. When raising a threshold that
requires more voting weight, add the members first. Account for both
thresholds and the executor at each step.

For example, reducing a 3-of-7 group to two members with
`[update_members, update_config]` fails at the CW4 hook. The hook sees
two remaining votes and a yes threshold of three. Lower the threshold
first, then run message `update_members`. If the no threshold would
also exceed the new total, lower it in the same config update.
Complete the [threshold-decrease runbook](#runbook-lowering-a-threshold)
before executing the combined proposal.

## Considered Options

- **Safe-style nonce order.** A stuck payout would block unrelated work.
- **Drop removed members' ballots.** Revokes old approvals and makes
  status depend on a CW4 lookup for each past voter.
- **Add an execution window.** Introduces a second deadline for passed
  proposals. Late no votes and reproposal cover the chosen retirement workflow.
- **Store a funds summary.** Adding up bank sends and Wasm funds would
  miss some Stargate effects. Clients can summarize decoded messages.
- **Raise the VM value limit.** Requires a runtime rebuild and coordinated
  chain upgrade. A storage split addresses vote and list costs within the cap.
- **Use an `IndexedMap`.** Secondary indexes add writes and storage.
  Dense IDs, ordered ballots, and item `open_ids` support the planned reads.
- **Use percentage thresholds.** Absolute weights give the Treasury and
  UD Ops explicit quorums. Existing percentage and quorum configs retain
  their legacy proposal denominators for compatibility.
- **Migrate to 2.1.0 first.** Adds another approval round without making the
  storage migration or rollout safer.

## Consequences

Multisig frontends and tools read the state-only response and fetch
`proposal_body` when reviewing actions. Raw readers use the new keys for
converted IDs. Smart queries keep unconverted IDs readable until the
incremental rewrite finishes.

Operating a multisig requires closing expired, unpassed proposals before
a threshold decrease and ordering membership and config changes so each
intermediate state passes the CW4 hook. Chain governance remains the
recovery path if the multisig cannot pass a repair.

### Open Gaps

- **Title size.** The contract does not impose a title length cap. Large
  titles increase the cost of loading and rewriting state.
- **Query headroom.** The chain-app test used 700-byte descriptions.
  Fifty records used 413,766 gas and returned 60,271 bytes in each
  direction. The test gives no bound for a full page with 4 KiB
  descriptions and full ballots.
- **Fixture provenance.** A clean rebuild with Rust 1.86.0 and Binaryen
  116 matched the committed gzip fixture's uncompressed SHA-256
  `cf062fddc996a7281c6fd7546647dbb799a28d2de4f7821333f7f41f29a79723`.
  Check the uploaded code's checksum against the reviewed artifact at rollout.
- **Older 2.0.1 artifacts.** Builds sharing that CW2 version differ in
  whether they accept a replacement ballot. Client eligibility checks for
  that release need the code ID, checksum, or simulation.
  [SaiDotFun/nibi-web#566](https://github.com/SaiDotFun/nibi-web/issues/566)
