# Search Bench

`searchbench` compares transaction search servers on generated blocks and
measures what a broad search costs. The reference server holds a node's block
store, state store and search indexes, and answers with the handlers in
`bft/rpc/core`. It has no consensus.

```sh
go build -tags pebbledb -o searchbench ./search/bench

# Reference server. -dir keeps the blocks for the next run.
./searchbench serve -db pebbledb -dir /path/to/chain -blocks 12000

# Compare another server with it. Exits 1 if any reply differs.
./searchbench diff -blocks 12000 http://127.0.0.1:26957 http://127.0.0.1:8080

# Run a search service against a reference server that keeps committing blocks,
# let things go wrong, then compare once it has indexed everything.
./searchbench check -blocks 600 -live 200 -faults kill,node,repeat,kill,quiet -- \
  nibiru-search --db /path/to/index --node http://127.0.0.1:26957 \
  --chain-id search-bench-1 --listen 127.0.0.1:26659

# Peak memory, latency and keys read while matches grow tenfold.
./searchbench mem -label go -- \
  ./searchbench serve -db pebbledb -dir /path/to/chain -blocks 12000

# The same blocks as JSON lines, in the serde form of BlockRecord.
./searchbench dump -blocks 1000 > blocks.jsonl
```

`diff` needs the `-seed`, `-mean-txs` and `-blocks` of the servers it compares,
because it draws its operands from the same chain.

## Generated Blocks

The body of a height depends only on the flags and the height. The blocks have
valid hashes, commits and links, so a feed can check them. They contain:

- bank transfers, EVM transactions with dotted event types and JSON values,
  Wasm trades, and phase-tagged block events
- failed transactions and empty blocks
- the same transaction included twice, across blocks and within one block, with
  every order of success and failure
- attributes that are not indexed, empty types, keys and values, slashes,
  Unicode, control characters, repeated keys, decimals, dates and times
- `bench.every = 'N'` on one transaction in N, for N of 1000, 100, 10 and 1

The server stores one block above the last one it indexes, because the Rust
service publishes a block only after it sees the next. `-interval 1s` commits
new blocks while serving and publishes them to WebSocket subscribers.

## Faults

`check -faults` takes a list. Each fault happens at a random moment between two
blocks, which `-fault-seed` decides.

- `kill`: SIGKILL the service and start it again.
- `node`: break every connection to the node and refuse new ones for a second.
- `repeat`: send subscribers the newest block twice more, then older ones.
- `disk`: leave no free space for 20 blocks. Restart the service if it stops.
- `quiet`: leave the last three blocks unannounced on an open connection, with
  no block after them. Then kill the service once more. Always comes last.

After each fault the service must reach the newest block and still cover every
height it covered before. The time this took is printed. Searches run all the
while. The service may refuse one, but an answer must equal the node's.

`disk` needs the index on a small file system. This makes one without root:

```sh
mkdir -p /tmp/small
unshare --user --map-root-user --mount sh -c '
  mount -t tmpfs -o size=64M tmpfs /tmp/small
  exec ./searchbench check -faults disk,kill -disk /tmp/small -- \
    nibiru-search --db /tmp/small/index --node http://127.0.0.1:26957 \
    --chain-id search-bench-1 --listen 127.0.0.1:26659'
```

## Known Differences

`diff` and `check` count two kinds of difference as `known` and do not fail on
them. Both follow from how the Rust service is meant to behave.

- A `tx_search` range on an attribute name with a slash, such as
  `wasm-sai/perp/trade.price <= 3.5`. Go returns nothing, because its index keys
  use the slash as a separator. The Rust service returns the matches, which
  `diff` does not check.
- A height that is not indexed, named with `=` or as the upper bound. With the
  index at 1000 and the chain at 1001, `tx.height < 1002` returns the matches so
  far in Go and an error in Rust. A client that pages by height would otherwise
  skip block 1001. The error can be retried. `diff` accepts it only if Rust alone
  returned an error.

An upper bound above the newest block means every indexed block on both servers,
and `tx.height > N` above the last block is an empty page on both. Those must
agree.

## Measurements

`mem` starts the command again for each measurement, so memory left over from
one search cannot count toward another. Peak memory is `VmHWM`, reset after the
server reports healthy. `GET /bench/reads` on the reference server returns the
number of index keys its iterators visited and the records it loaded by key.
For the Rust service, `mem` takes the scanned keys from `keys_read` at
`/coverage` and leaves the other columns out.

## Results

Peak memory in MiB for a page of 30, on 12,000 blocks in Pebble with 79,797
searchable matches at the largest size. The sizes are 73, 775, 7,962 and 79,797
matches.

- Go with position paging, one client: 44, 53, 61 and 63. With four clients:
  43, 54, 62 and 67.

It reads as many index keys as there are matches, and one stored record for each
match.
