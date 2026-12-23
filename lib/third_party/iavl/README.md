# IAVL

In-tree copy of [github.com/cosmos/iavl](https://github.com/cosmos/iavl)
v0.20.0, cut to what Nibiru uses: load, get, iterate, set, remove, save,
prune, fast nodes, export, import and the ICS23 proofs the SDK store serves.
The root `go.mod` replaces `github.com/cosmos/iavl` with this directory.

Root hashes and the on-disk format match upstream. `upstream_test.go` replays
seeded operation sequences and compares them with `testdata/upstream.json`,
and loads `testdata/upstream.db`, both written by upstream v0.20.0. Regenerate
them with `scripts/upstream-golden.sh` from the repository root.

`reader.go` opens a database without writing to it and serves the migration
to flat storage: `ImmutableTree.Records` streams one version's live records
in key order and `Changes` walks the differences between two versions.
