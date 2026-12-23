# Test Traces

Both come from one Go localnet with throwaway keys. `../FORMAT.md` describes
the files. The Wasm code is left out, because the tests do not run it.

- `trace`: every block from genesis.
- `late`: three blocks from height 20, with the state before them.

The localnet runs transfers, staking, Wasm and EVM transactions, and some that
fail inside a block. To record it again, from the root of the repository:

```sh
go build -tags pebbledb -o /tmp/nibid ./x/cli
python3 node/crates/replay/export/localnet.py --nibid /tmp/nibid --home /tmp/net
go run -tags pebbledb ./node/crates/replay/export -home /tmp/net -out /tmp/trace
go run -tags pebbledb ./node/crates/replay/export -home /tmp/net -out /tmp/late -from 20 -to 22
```

The recorder needs `cast` from Foundry.
