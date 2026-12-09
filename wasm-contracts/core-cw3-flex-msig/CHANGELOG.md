# CW3 Flexible Multisig Changelog

## 2.1.0

- An absolute no threshold makes a proposal permanently Rejected, even when the yes threshold is met. For absolute-count yes thresholds, new instances default to the same weight for no. Other threshold kinds require an explicit no threshold.
- Voters can replace ballots before expiry. After expiry, a voter can cast or replace a ballot with no while the proposal still has Passed status. The proposal becomes Rejected if the vote reaches the no threshold or drops yes weight below the passing requirement.
- CW3 contracts can migrate from an older version with a `reject_threshold` payload. Migration preserves existing proposals, ballots, and configuration in storage.
- Query the no threshold with `reject_threshold` or read the field in the `config` response. Rust clients decoding `config` as the stored `Config` type must switch to `ConfigResponse`.
- CW3 events report vote replacements, vote weights, rejection by the no threshold, final execute and close status, and migration versions.
- Rejection commits even when a deposit refund fails. Anyone can retry a failed refund to the original proposer.
