# CW3 Flexible Multisig Changelog

## 2.25.0

- Store immutable proposal messages separately from state and inline ballots.
- List proposal state without messages and fetch messages with `proposal_body`.
- Migrate from 1.0.1 or 2.1.0, then convert legacy proposals in permissionless batches.
- Allow self-proposals to update config. Registered CW4 hooks reject membership changes that would disable voting or execution.
- Apply the current absolute thresholds, current voting membership, and weights recorded when each ballot was cast.
- Restart expired proposals with fresh voting and links to the original body.

## 2.1.0

- An absolute no threshold makes a proposal permanently Rejected, even when the yes threshold is met. For absolute-count yes thresholds, new instances default to the same weight for no. Other threshold kinds require an explicit no threshold.
- Voters can replace ballots before expiry. After expiry, a voter can cast or replace a ballot with no while the proposal still has Passed status. The proposal becomes Rejected if the vote reaches the no threshold or drops yes weight below the passing requirement.
- CW3 contracts can migrate from an older version with a `reject_threshold` payload. Migration preserves existing proposals, ballots, and configuration in storage.
- The `reject_threshold` query exposes the no threshold. The `config` response preserves its existing wire format.
- CW3 events report vote replacements, vote weights, rejection by the no threshold, final execute and close status, and migration versions.
- Rejection records eligible refunds for a separate `claim_refund` execute. Anyone can claim on behalf of the original proposer.
