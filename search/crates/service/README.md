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
one exists, and compares everything, events and logs included. Until then a search
can return a block that only the node's own stores vouch for. No header commits to
events and logs, so over RPC and over the stream they are what the node says.

The index keeps the lowest height that is not confirmed yet. Every start continues
the comparison from there, also without `--stream` and however many blocks were
added since. If a block differs, the service stops with `conflicting block at
height N`, and stops again at every start: the index holds a wrong block, so delete
`--db` and the Ethereum index beside it. A block that `--node` has pruned is read
from `--archive`. If that lacks it too, the service stops and names the height.

At most 100 blocks can wait for this comparison. After that the service uses RPC
until they are confirmed. Clients may already have cached a `/tx` reply for a day
from a block that is found to be wrong later.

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

`eth_getLogs`, `eth_getTransactionReceipt`, `eth_getBlockReceipts`,
`eth_getTransactionByHash` and `eth_getTransactionLogs` are answered as JSON-RPC
at `/`, like the node's Ethereum server on its own port. For a hash that is in no
indexed block, `eth_getTransactionByHash` asks the node for the start of its
mempool.

Receipts and logs have an index of their own, in a second directory: `--db` with
`.evm` added, unless `--evm-db` names another. The service fills it from the first
index, so it can be deleted. Delete it whenever you delete `--db`: the service does
not start with an Ethereum index of another chain, or one that has blocks the
first index lacks.
`/coverage` lists its heights in `evm_coverage`, and `/health` also fails when it
is more than `--max-lag` blocks behind the first index.

Block bodies for `block_search` and proofs for `prove=true` are read from the
node, and only for the returned page.

## Node Settings

- `tx_index.indexer` in `config.toml` may be `"null"` if clients send `tx`,
  `tx_search` and `block_search` to this service. The transaction routes of REST
  (`/cosmos/tx/v1beta1/txs`) and gRPC then stop, and this service has no
  replacement for them.
- Set `json-rpc.enable-indexer = true` in `app.toml` before that, unless clients
  send `eth_getTransactionReceipt`, `eth_getTransactionByHash` and
  `eth_getTransactionLogs` to this service too. The setting is off by default, and
  the node then finds Ethereum transactions through `tx_index`. With both off,
  `debug_traceTransaction` fails, and this service has no replacement. The node
  also answers `eth_getTransactionReceipt` with `null`, which wallets read as
  pending.
- Keep `storage.discard_abci_responses = false`. This service reads
  `/block_results`, which stops without the stored responses.

## Metrics

`--metrics 127.0.0.1:26661` serves `/metrics` for Prometheus on a port of its own.
It is off by default, as in the Go node. All names start with `nibiru_search_`:

- `indexed_height`, `node_height`, `missing_heights`, `evm_indexed_height` and
  `evm_missing_heights`. Alert when `node_height - indexed_height` stays large, and
  when `node_height` stops rising, because a silent node keeps its last value.
- For each `method`: `requests_total`, `not_indexed_total` (refused for a missing
  height), `time_limit_total` (reached `--search-seconds`), `busy_total` (no free
  search place) and `replies_full_total` (no memory left for the reply). One call
  can count for more than one of these reasons, so do not add them up. A call whose
  client left before its end is not counted.

## Differences From the Go Node

- A search that names a height outside the index, with `=` or as an upper bound
  at the newest block, returns the error `heights A..=B are not indexed`. So does
  a search over a gap. Go returns the matches it has. A search without an
  upper bound, or with one above the newest block, can lack the newest block, and
  `/coverage` gives the last indexed height. `event_search` lists the ranges it
  searched in `coverage`, as Go does.
- A transaction that is included again counts at its last inclusion, as in Go. Until
  that block is indexed, a search can return the earlier inclusion without an
  error. After a stop of more than 1,024 blocks this can last longer, because the
  missing blocks are filled in later.
- A numeric or time comparison works on event types with a slash, such as
  `wasm-sai/perp/trade.leverage > 5`. Go returns no matches for these.
- A search ends after `--search-seconds`, and waits as long for one of
  `--max-searches` places. Over the whole chain, this limit can stop `EXISTS`,
  `CONTAINS`, number and time comparisons, `tx.height` on its own, several `=`
  conditions that each match many transactions, and pages far into a long result.
  A height range, such as `tx.height >= A AND tx.height <= B`, avoids it, because
  only those heights are read. The service logs such a search as `time limit
  reached: METHOD: KEYS AND OPERATORS`, without values and at most once a second.
- `eth_getLogs` returns an error for heights that are not indexed, also above the
  newest block. Go returns an empty list there. `eth_getBlockReceipts` is new.
- `eth_getTransactionByHash` can answer `null` for about one block after a
  transaction leaves the mempool, because without `--stream` the service indexes a
  block once its successor arrives. Go has the same moment, only shorter.
- `latest` in `eth_getLogs` is the last height of the Ethereum index, which can be
  a few blocks behind the node. A client that polls by block number should name
  the number in `toBlock`: it then gets an error instead of missing logs.
- A reply that takes longer than 10 seconds to send is cut off, as in Go. All
  replies being sent may use 256 MiB together. Above that, a search returns the
  error `too many replies are being sent, try again`.
- `/tx` lets clients keep a transaction for a day only if it succeeded and no
  height is missing from the index. A failed one can be included again. Go allows
  it for every transaction it finds, and over JSON-RPC also for a failed lookup.
- Errors for malformed or unknown arguments of `eth_` methods have the code of the
  Go node, but other wording.
- The `data` text of errors for malformed JSON is worded differently. Codes,
  messages and HTTP status are the same.
