# flat-shadow

Replays a node's committed blocks through two Nibiru apps in one process, one
on IAVL and one on the flat store, and stops at the first difference.

```sh
go run -tags pebbledb ./contrib/flat-shadow \
  --blocks ~/copy/node --iavl ~/copy/iavl --shadow ~/copy/flat
```

- `--blocks` is a node home with `data/blockstore.db`, `data/state.db` and
  `config/genesis.json`. The state database must still hold the validators for
  each replayed height.
- `--iavl` and `--shadow` each need their own home, because each app locks its
  own Wasm directory. A home without application state starts from genesis. The IAVL app uses
  `data/application.db` and the flat store uses `data/flat.db`.
- `--control` runs IAVL on both sides. Run it first: a difference there does
  not come from the flat store.
- `--scan-every N` compares the whole state every N blocks.

The replay commits blocks to both application databases. Use copies, never the
home of a running node.

## What It Checks

For each block:

1. Each app's results hash (code, data, gas wanted and gas used) equals the one
   in the next block header. The IAVL app hash must match too.
2. Both apps return the same result, gas, event list, log, validator updates and
   consensus parameter updates.
3. Every key that either app wrote has the same committed value in both.
4. Each store commits the hash it reported before the commit, at the block's
   height and time.

All records of all persistent stores are compared at the start and at the end.
This finds a record that changed without a reported write.

An interrupted run can be repeated. An app that is behind catches up alone and
is then compared again. The exit code is 0 without a difference and 1 otherwise.

## Localnet Checks

`localnet.py` moves a one-validator localnet from IAVL to the flat store and
kills it several times. `localnet_history.py` checks what comes after the
switch: heights below it before and after `flat-backfill`, pruning past it, and
a second node that joins by state sync. Each script needs `cast`, the default
localnet ports and a new `--home`; the second one also uses those ports plus
10000. Build `nibid`, `flat-import` and `flat-backfill` with `-tags pebbledb`.
