# cometbft-db

Nibiru's copy of [cometbft-db] v0.11.0, the key-value interface that the
consensus engine and the Cosmos SDK stores open their databases through.

It keeps four backends:

- **Pebble** (`pebbledb`): the backend Nibiru nodes run on. It is always
  compiled in; the `pebbledb` build tag is no longer needed.
- **GoLevelDB** (`goleveldb`): kept so existing databases can be opened and
  converted to Pebble.
- **MemDB** (`memdb`): an in-memory B-tree for tests and caches.
- **PrefixDB**: a wrapper that namespaces keys inside another database.

CLevelDB, BoltDB, RocksDB and BadgerDB were removed with their dependencies and
build tags. On-disk formats and sync behavior of the kept backends are
unchanged from upstream.

The root `go.mod` points `github.com/cometbft/cometbft-db` here with a replace
line, so import paths stay the same.

`conformance_test.go` runs the same operations, iterators, batches and reopen
against every backend.

[cometbft-db]: https://github.com/cometbft/cometbft-db
