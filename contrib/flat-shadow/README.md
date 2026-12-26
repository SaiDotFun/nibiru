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
- `--flat-from N` is for a chain that switched stores: N is the first height it
  committed on flat, H+1 below. From there the flat app must reproduce the
  recorded app hashes, and IAVL is compared by results and records only.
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

## Localnet Runs

Two scripts move a localnet from IAVL to the flat store. The app hash changes
at the switch, so `nibid start --flat-store` accepts `nibiru-localnet-` chain
IDs only.

```sh
go build -tags pebbledb -o /tmp/bin/nibid ./x/cli
go build -tags "pebbledb nibiru_upgrade_e2e_next" -o /tmp/bin/nibid-next ./x/cli
go build -tags pebbledb -o /tmp/bin/flat-import \
  ./lib/cosmos-sdk/store/flat/migrate/live/flat-import
contrib/flat-shadow/localnet.py --nibid /tmp/bin/nibid \
  --flat-import /tmp/bin/flat-import --home /tmp/one
contrib/flat-shadow/localnet4.py --nibid /tmp/bin/nibid \
  --next-nibid /tmp/bin/nibid-next \
  --flat-import /tmp/bin/flat-import --home /tmp/four
```

- `localnet.py` runs one validator to height H on IAVL, imports H, and starts the
  home on flat. After each start it reads the heights that BFT found, because BFT
  replays blocks that the app lost. `--crashes 13` also crashes copies of that home
  from block H+1 on (`FAIL_TEST_INDEX`) and tries a rollback below the import, and `--kills 5` stops the node with SIGKILL
  between transactions. That keeps the page cache, so it does not test fsync.
- `localnet4.py` halts four validators at the same H and imports each home
  separately. All four must return the same app hash from H+1 on. Then governance
  passes a software upgrade that changes no store: every node halts at that height
  and goes on with `--next-nibid`. Last, one node rolls back a block, without and
  with `--hard`.
  - `--live-switch`: the nodes import while they run and switch at a restart.
    `--bulk 150000` makes the import last long enough to watch.
    Each node restarts right after its own stop, as under a supervisor. Do not wait
    for all of them: two of four can stop with a block that the others still need.
  - `--late-node`: one node block-syncs to the switch height after the others.
  - `--two-behind`: first, on copies, two nodes are blocks behind when the other two
    stop. They must get the missing blocks from those once these run on flat.
  - `--old-heights`: with either one, compares answers for heights below the switch
    with those of a copy on IAVL.
  - `--kills`: also stops nodes with SIGKILL, one of them in each phase of the live
    switch, and later all four at once. In our runs the kills of all four fell
    between commits, so only the crash points of `localnet.py` hit a commit.

`one_upgrade.py` upgrades four validators straight from the released v2.25.0 to the
flat store at one governance height, without a new setting. One node is killed during its
import, one stops inside the upgrade block and one starts late, on Pebble and on
GoLevelDB. It compares old heights with the answers of v2.25.0. Build `--old` from the
tag, and `--new` with an overlay that gives the upgrade the chain ID of the localnet:

```sh
sed 's/"cataclysm-1", "nibiru-testnet-2"/"nibiru-localnet-0"/' app/upgrades/v3_0_0.go >/tmp/v3_0_0.go
echo "{\"Replace\": {\"$PWD/app/upgrades/v3_0_0.go\": \"/tmp/v3_0_0.go\"}}" >/tmp/localnet.json
go build -tags pebbledb -overlay /tmp/localnet.json -o /tmp/bin/nibid-v3 ./x/cli
contrib/flat-shadow/one_upgrade.py --old /tmp/bin/nibid-v2.25.0 --new /tmp/bin/nibid-v3 \
  --home /tmp/one-upgrade
```

Header H+1 still carries the IAVL hash of H. Header H+2 is the first with a
flat hash. Both scripts need `cast` and a new `--home`. They also need Linux,
because the nodes listen on `127.0.0.10` to `127.0.0.14`, with peers on port 27656.
Each has its own gRPC port on `127.0.0.1`, from 19100 to 19104, because EVM RPC
always dials gRPC there. That keeps them apart from a localnet on the default
addresses. A failed check does not end the run, but the exit code is then 1. Only
EVM calls that fail on IAVL stop it at once.
