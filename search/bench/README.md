# Search Bench

`searchbench` compares transaction search servers, on generated blocks or beside
a running node, and measures what a broad search costs. The reference server holds a node's block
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

# Compare a search service with a running node, also for Ethereum logs and
# receipts. The values in the searches come from that node's blocks.
./searchbench live -node http://127.0.0.1:26657 -node-evm http://127.0.0.1:8545 -rust http://127.0.0.1:26659

# Peak memory, latency and keys read while matches grow tenfold.
./searchbench mem -label go -- \
  ./searchbench serve -db pebbledb -dir /path/to/chain -blocks 12000

# The same blocks as JSON lines, in the serde form of BlockRecord.
./searchbench dump -blocks 1000 > blocks.jsonl
```

`diff` needs the `-seed`, `-mean-txs` and `-blocks` of the servers it compares,
because it draws its operands from the same chain.

`live` fails if a reply differs, and also if a method had fewer than `-min` replies
with matches, because two empty servers agree on everything. All searches end at
the height the node had at the start, so new blocks change no answer. Go has no
`eth_getBlockReceipts`, so those replies are compared with the node's single
receipts.

The Ethereum methods are `eth_getLogs`, `eth_getTransactionReceipt`,
`eth_getTransactionByHash` and `eth_getTransactionLogs`, the last three for every
transaction of the chain, and `eth_getBlockReceipts`.

## The REST Routes of a Node

A node can forward its transaction searches to the service (`rpc.search_service_url`
in `config.toml`). `live` compares `GET /cosmos/tx/v1beta1/txs` and
`/cosmos/tx/v1beta1/txs/{hash}` on such a node with a node that uses its own index,
if it gets both REST addresses:

```sh
./searchbench live ... -rest-node http://127.0.0.1:1317 -rest-forwarding http://127.0.0.1:2317
```

`-rest-only` leaves out everything else. Both nodes must follow the same chain. The
forwarding node must run with `indexer = "null"`, and the run stops if its index is
on. With an index it would answer by itself whenever the service fails, and the
comparison would show nothing about the service. The searches cover `events`,
`page`, `limit` and `order_by`. A forwarding node may answer that an unknown hash
could be in a block that is not indexed yet. That counts as `known` only if the
first node does not find it either.

## The Newest Block

A search service indexes a block shortly after the node makes it. A client that
pages by height and gets a page without the newest block, and without an error,
skips that block for good. So `live` ends with a check of 30 new blocks (`-tip`).
Whenever the node has a new block H, it asks at once for the last ten heights up to
H, and then up to H+1. When the node and the service both have those blocks, it compares
the answers with the node's and counts them:

- `complete`: every match that the node had when asked.
- `refused`: an error that says which heights are not indexed. The client can ask
  again after a block or two.
- `declared`: `event_search` returned fewer heights and says so in `coverage`.
- `behind`: only for H+1, which is above the newest block. As in Go, such a search
  covers everything indexed so far. The answer is complete up to the height that
  `/coverage` named just before.
- `short`: matches are missing and nothing says so. This fails the run.
- `wrong`: anything else, such as a gap in the middle. This fails the run.

A missing block shows only if it has matches. So the run also fails if a method met
fewer than three newest blocks with matches: send transactions meanwhile. `-tip 0`
leaves this check out.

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

`diff`, `check` and `live` count two kinds of difference as `known` and do not
fail on them. Both follow from how the Rust service is meant to behave.

- A `tx_search` range on an attribute name with a slash, such as
  `wasm-sai/perp/trade.price <= 3.5`. Go returns nothing, because its index keys
  use the slash as a separator. The Rust service returns the matches, which
  `diff` does not check.
- A height that is not indexed, named with `=`, or an upper bound at a height that
  the chain has and the index lacks. With the index at 1000 and the chain at 1001,
  `tx.height < 1002` and `tx.height = 5000` are errors in Rust. Go answers from the
  blocks it has. A client that pages by height would otherwise skip block 1001. The
  error can be retried. `diff` accepts it only if Rust says that the heights are not
  indexed. The same holds for `tx` with an unknown hash while a block above the
  index could hold it, but only if the node does not find the transaction either.

An upper bound above the newest block returns every indexed match on both servers.
`tx.height > N` above the last block is an empty page on both. Those must agree.

`live` also accepts an `eth_` request that both servers refuse with the same error
code and different messages. It prints both texts. Error texts of the Cosmos
methods must be equal.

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

- Go with position paging at `cac8cf68c`, one client: 44, 53, 61 and 63. With four
  clients: 43, 54, 62 and 67. Its raw rows are not kept here.
- Rust service, one client: 90, 89, 88 and 88. With four clients: 93, 92, 92 and
  93. It holds about 86 when idle, where Go holds 30. An index cache of 16 MiB
  instead of the default 256 made no clear difference. Its raw rows are in
  `results/`. Other builds shared the machine, so the latencies there are rough.

All read about one index key for each match. Go also reads one stored record for
each match.
