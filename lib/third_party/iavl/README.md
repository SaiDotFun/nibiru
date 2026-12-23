# IAVL

In-tree copy of [github.com/cosmos/iavl](https://github.com/cosmos/iavl)
v0.20.0, cut to what Nibiru uses: load, get, iterate, set, remove, save,
prune, fast nodes, export, import, and the ICS23 proofs the SDK store serves
while IBC remains. The root `go.mod` replaces `github.com/cosmos/iavl` with
this directory. It is deleted whole once application state moves to flat
records.

Root hashes and the on-disk format match upstream. `upstream_test.go` replays
seeded operation sequences and compares them with `testdata/upstream.json`,
then loads `testdata/upstream.db`. Upstream v0.20.0 wrote both. Regenerate
them from the repository root with `scripts/upstream-golden.sh`.
