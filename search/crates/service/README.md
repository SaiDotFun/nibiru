# nibiru-search

Indexes a chain from a node's RPC and answers the node's search methods from its
own index. The node needs no change. [Node Settings](#node-settings) says which of
its own indexes it can then do without.

```sh
nibiru-search --db /var/lib/nibiru-search --chain-id cataclysm-1 \
  --node http://127.0.0.1:26657 --archive https://rpc.archive.nibiru.fi
```

`--node` is followed for new blocks. `--archive` supplies history, and defaults
to `--node`. Stop the service at any time: the next start continues from the
heights that are already indexed. `nibiru-search --help` lists the limits.

## Block Stream

RPC can serve a block only after the next one is committed, so the index is one
block behind the node. A node with a block stream (`bft/blockstream`) sends each
block as soon as it is committed. Use it with `--stream`:

```sh
nibiru-search ... --node http://127.0.0.1:26657 --stream /run/nibiru/blocks.sock
```

It is off by default, and `--node` is still required. RPC delivers every height
that the stream does not: when the socket is missing or closes, when a block is
damaged or skipped, and when the stream is more than a second later than RPC.
The log says when this starts and when the stream is in use again. No height is
left out.

Every block passes the same checks, but not at the same time:

| Check | RPC | Stream |
|---|---|---|
| Chain ID, height, parent hash | before indexing | before indexing |
| Transaction hash of each transaction | before indexing | before indexing |
| The next header names this block | before indexing | one block later |
| Transactions match the block's header | before indexing | one block later |
| Results match the next header | before indexing | one block later |

For the last three, the service reads the same block from `--node` when the next
one exists, and compares everything, events and logs included. Until then a
search can return a block that only the node's own stores vouch for. If a block
differs, the service stops with `conflicting block at height N`. The index then
holds a wrong block, so delete it and start again.

At most 100 blocks can wait for this comparison. After that the service uses RPC
until they are confirmed. After a start it compares the newest 100 blocks again.

## Methods

`tx`, `tx_search`, `block_search` and `event_search` take the arguments of the
Go node, as URLs (`/tx?hash=0x...`) or as JSON-RPC at `/`, and return the same
JSON. Two more methods report on the service:

- `/health` returns `{}`. It fails when nothing is indexed, when the node has
  been silent for 30 seconds, or when the index is more than `--max-lag` blocks
  behind.
- `/coverage` returns the indexed height ranges, the number of missing heights
  and `keys_read`, a counter of index reads since the start.
  `chain_id`, `highest_height` and `highest_hash` name the newest indexed block,
  so a client can compare them with its node. They are absent while nothing is
  indexed.

`eth_getLogs`, `eth_getTransactionReceipt` and `eth_getBlockReceipts` are
answered as JSON-RPC at `/`, like the node's Ethereum server on its own port.
Their index is a second directory, `--db` with `.evm` added unless `--evm-db`
names another. The service fills it from the first index, so it can be deleted.
Delete it whenever you delete `--db`: the service does not start with an Ethereum
index of another chain, or one that has blocks the first index lacks.
`/coverage` lists its heights in `evm_coverage`, and `/health` also fails when it
is more than `--max-lag` blocks behind the first index.

Block bodies for `block_search` and proofs for `prove=true` are read from the
node, and only for the returned page.

## Node Settings

- `tx_index.indexer` in `config.toml` may be `"null"` if clients send `tx`,
  `tx_search` and `block_search` to this service. The transaction routes of REST
  (`/cosmos/tx/v1beta1/txs`) and gRPC then stop, and this service has no
  replacement for them.
- Set `json-rpc.enable-indexer = true` in `app.toml` before that. It is off by
  default, and the node then finds Ethereum transactions through `tx_index`. With
  both off, `eth_getTransactionByHash`, `eth_getTransactionLogs` and
  `debug_traceTransaction` fail, and this service has no replacement. The node also
  answers `eth_getTransactionReceipt` with `null`, which wallets read as pending,
  so send that call to this service.
- Keep `storage.discard_abci_responses = false`. This service reads
  `/block_results`, which stops without the stored responses.

## Differences From the Go Node

- A search that names a height outside the index, with `=` or as an upper bound
  at the newest block, returns the error `heights A..=B are not indexed`. So does
  a search over a gap. Go returns the matches it has. A search without an
  upper bound, or with one above the newest block, can lack the newest block, and
  `/coverage` gives the last indexed height. `event_search` lists the ranges it
  searched in `coverage`, as Go does.
- A numeric or time comparison works on event types with a slash, such as
  `wasm-sai/perp/trade.leverage > 5`. Go returns no matches for these.
- A search ends after `--search-seconds`, and waits as long for one of
  `--max-searches` places.
- `eth_getLogs` returns an error for heights that are not indexed, also above the
  newest block. Go returns an empty list there. `eth_getBlockReceipts` is new.
- `latest` in `eth_getLogs` is the last height of the Ethereum index, which can be
  a few blocks behind the node. A client that polls by block number should name
  the number in `toBlock`: it then gets an error instead of missing logs.
- A reply that takes longer than 10 seconds to send is cut off, as in Go. All
  replies being sent may use 256 MiB together. Above that, a search returns the
  error `too many replies are being sent, try again`.
- Clients may cache a found transaction for a day, but not a failed lookup, and
  nothing while heights are missing from the index.
- Errors for malformed or unknown arguments of `eth_` methods have the code of the
  Go node, but other wording.
- The `data` text of errors for malformed JSON is worded differently. Codes,
  messages and HTTP status are the same.
