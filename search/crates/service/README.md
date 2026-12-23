# nibiru-search

Indexes a chain from a node's RPC and answers the node's search methods from its
own index. The node needs no change and can run with its indexers off.

```sh
nibiru-search --db /var/lib/nibiru-search --chain-id cataclysm-1 \
  --node http://127.0.0.1:26657 --archive https://rpc.archive.nibiru.fi
```

`--node` is followed for new blocks. `--archive` supplies history, and defaults
to `--node`. Stop the service at any time: the next start continues from the
heights that are already indexed. `nibiru-search --help` lists the limits.

## Methods

`tx`, `tx_search`, `block_search` and `event_search` take the arguments of the
Go node, as URLs (`/tx?hash=0x...`) or as JSON-RPC at `/`, and return the same
JSON. Two more methods report on the service:

- `/health` returns `{}`. It fails when nothing is indexed, when the node has
  been silent for 30 seconds, or when the index is more than `--max-lag` blocks
  behind.
- `/coverage` returns the indexed height ranges, the number of missing heights
  and `keys_read`, a counter of index reads since the start.

Block bodies for `block_search` and proofs for `prove=true` are read from the
node, and only for the returned page.

## Differences From the Go Node

- A `tx`, `tx_search` or `block_search` that needs a height outside the index
  returns the error `heights A..=B are not indexed`. Go returns the matches it
  has. `event_search` lists the ranges it searched in `coverage`, as Go does.
- A numeric or time comparison works on event types with a slash, such as
  `wasm-sai/perp/trade.leverage > 5`. Go returns no matches for these.
- A search ends after `--search-seconds`, and waits as long for one of
  `--max-searches` places.
- Clients may cache a found transaction for a day, but not a failed lookup.
- The `data` text of errors for malformed JSON is worded differently. Codes,
  messages and HTTP status are the same.
