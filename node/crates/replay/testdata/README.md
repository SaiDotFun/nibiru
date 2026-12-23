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

## Chains With Contracts

`chains` holds four chains in which staking, slashing, distribution, gov,
token factory, sudo, epochs and mint are contracts. `src/nibiru_test.rs` repeats
them on the Rust node, without Go. Each is a whole chain from genesis, and
its first blocks take it through the upgrade to contracts.

- `contracts.bin.gz`: messages of token factory, sudo, inflation and evidence,
  and governance changes the parameters of auth, bank and token factory.
- `mint.bin.gz`: ends of epochs, with inflation on, off, and with new parameters.
- `hooks.bin.gz`: a contract that lists calls for the start and end of a block.
  Some of them fail.
- `staking.bin.gz`: messages of staking, slashing, distribution and gov, with
  transfers and a contract in the same blocks. A second validator joins, is
  jailed, and comes back. One proposal passes and one is rejected.
- `wasm/CHECKSUM.wasm.gz`: the code of the modules. It is a copy, because a new
  build in `x/` has another checksum than the recorded chain.
  `record.py` overwrote the folders that a local build had left in some of them.

To record them again, check out commit `8d1e06ea3` of `ud/rome-m4-stakingnet`
beside this work tree, and run from the root of this one:

```sh
git worktree add --detach /tmp/chains-go 8d1e06ea3
python3 node/crates/replay/export/chains/record.py /tmp/chains-go node/crates/replay/testdata/chains
```

It takes about ten minutes and uses Python's standard library only. If the Go
node does not find `libwasmvm.x86_64.so`, name its directory in
`LD_LIBRARY_PATH`. It prints the first block with contracts, which the test
needs. A new recording has other keys, times and heights, so change the
numbers in the test too, after reading each difference it reports.
