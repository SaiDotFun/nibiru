---
description: Search indexed Nibiru transactions and events, page through historical results, and stream live events.
---

# Search Transactions and Events

Use `nibiru q search` when you need to find a transaction, inspect an event
emitted during block execution, or watch for new events. Pick the operation
based on what you want back.

| Operation | Returns | Nibiru BFT RPC |
| --- | --- | --- |
| `query { txs }` | One row per matching transaction, including its result code | `tx_search` |
| `query { events }` | One row per matching event, including block events outside transactions | `event_search` |
| `subscription { events }` | A stream of matching live events, with optional block ticks | WebSocket `subscribe` |

The CLI validates the GraphQL document, converts its arguments to JSON-RPC,
and uses its field selections to shape the output. Give the CLI your Nibiru
BFT RPC endpoint. For the examples below, run a compatible localnet and use
heights, hashes, and addresses from that network. The Sai examples require
a network where the Sai Perps contracts emit those events.

```bash
RPC=http://127.0.0.1:26657
WS=ws://127.0.0.1:26657
nibiru q search --schema
```

The schema command works offline. If `q search` is missing, check which
`nibiru` binary your shell resolves. A schema with `Query` but without
`Subscription` supports only historical search. The live examples require a
CLI and node with structured subscription support. Historical event search
also requires the node's event index.

Use `--gql` for an inline document or `--file search.graphql` to read a file.
Use `--file -` for stdin. Pass GraphQL variables as a JSON object with
`--variables`. If a document contains multiple operations, use
`--operation` to select one by name. For a TLS-enabled RPC endpoint, use
`https://` for historical requests and `wss://` for the WebSocket example.

## Find Transactions

Search an inclusive height range and put the newest transactions first.
Change the bounds to a range with activity on your node.

```bash
nibiru q search --node "$RPC" --gql '{
  txs(where: {height: {gte: 120, lte: 150}}, first: 2, page: 1, order: DESC) {
    nodes { hash height index code gasUsed }
    totalCount
  }
}'
```

The CLI puts the selected `nodes` in the top-level `txs` array and
`totalCount` in `txsTotalCount`. Increment `page` if the count exceeds
the rows seen so far. Keep the bounds and the sort order fixed. A transaction
result code of `0` means it succeeded.

Look up a hash returned by the first command, or substitute another known
transaction hash.

```bash
TX_HASH=REPLACE_WITH_TRANSACTION_HASH
nibiru q search --node "$RPC" \
  --variables "$(jq -nc --arg hash "$TX_HASH" '{hash: $hash}')" \
  --gql 'query ByHash($hash: String!) {
    txs(where: {hash: $hash}) {
      nodes { hash height code events { type attributes } }
    }
  }'
```

To find transactions from events they emitted, put event groups inside
`where.events`. This example finds transactions with a Wasm event whose
indexed `_contract_address` matches the supplied contract address.

```bash
WASM_CONTRACT=nibi1REPLACE_WITH_CONTRACT_ADDRESS
nibiru q search --node "$RPC" \
  --variables "$(jq -nc --arg contract "$WASM_CONTRACT" '{contract: $contract}')" \
  --gql 'query ContractTxs($contract: String!) {
    txs(where: {
      height: {gte: 120, lte: 150}
      events: [{type: "wasm", attributes: [{key: "_contract_address", eq: $contract}]}]
    }, first: 10) {
      nodes { hash height code }
      totalCount
    }
  }'
```

Every group must match an event in the transaction. Within a group, all
attribute conditions must match the same event. Transaction filters search
only attributes marked for indexing.

## Find Individual Events

```bash
nibiru q search --node "$RPC" --gql '{
  events(where: {
    height: {gte: 120, lte: 150}
    phases: [TX, END_BLOCK]
    type: "wasm-sai/perp/market_order_filled"
    attributes: [{key: "trader", exists: true}]
  }, first: 10) {
    nodes { height phase txIndex txHash eventIndex type attributes event }
    nextCursor
    coverage { minHeight maxHeight }
  }
}'
```

The phase tells you where the event was emitted in block execution.

| Phase | Where It Was Emitted | Transaction Metadata |
| --- | --- | --- |
| `BEGIN_BLOCK` | Block-level processing before transactions | `txIndex` and `txHash` are `null` |
| `TX` | Execution of a transaction | `txIndex` is zero-based within the block. `txHash` can be `null` for retained results indexed without the original block body. |
| `END_BLOCK` | Block-level processing after transactions | `txIndex` and `txHash` are `null` |

Omit `phases` to search all three. The event's zero-based `eventIndex`
is local to its transaction or block phase. Results come back in block
execution order. For a fill, `attributes` might be
`{"trader":"nibi1..."}` and `event` wraps it as
`{"wasm-sai/perp/market_order_filled":{"trader":"nibi1..."}}`.
Both keep the first stored value for each key when a key repeats.
The filter can still match a later occurrence.

Use one operator per attribute condition.

| Operator | Matches |
| --- | --- |
| `{key: "trader", eq: "nibi1..."}` | The raw string `nibi1...` |
| `{key: "trader", jsonStringEq: "nibi1..."}` | A stored JSON string whose decoded value is `nibi1...`, for example a value that includes the surrounding quotes |
| `{key: "trader", exists: true}` | A `trader` attribute with any value, including an empty value |

### Continue an Event Search

Save this document as `events.graphql`. Use a covered range with multiple
events when trying the example.

```graphql
query EventPage($after: String) {
  events(where: {height: {gte: 120, lte: 150}}, first: 2, after: $after) {
    nodes { height phase txIndex eventIndex type }
    nextCursor
    coverage { minHeight maxHeight }
  }
}
```

```bash
first_page=$(nibiru q search --node "$RPC" --file events.graphql)
printf '%s\n' "$first_page" | jq .
cursor=$(jq -r '.eventsNextCursor // empty' <<< "$first_page")

if [ -n "$cursor" ]; then
  nibiru q search --node "$RPC" --file events.graphql \
    --variables "$(jq -nc --arg cursor "$cursor" '{after: $cursor}')"
fi
```

`nextCursor` is the field selected in the GraphQL document.
`eventsNextCursor` is that field's name in the CLI's flattened JSON.
The raw `event_search` RPC calls it `next_cursor` and omits it at the
end. The CLI returns `null` at the end if you selected `nextCursor`.
Pass the cursor back unchanged. It continues after the last event returned
and keeps the first page's upper height, so newly committed blocks stay
out of the current search. Use the same RPC node and `where` filter.
If a backfill changes covered heights within that window, restart the search.

The CLI prints the selected `coverage` as `eventsRange`. Its inclusive
intervals describe the heights indexed within the query window, including
heights with no events. An empty `events` array with full coverage means
there were no matches. An empty or partial `eventsRange` leaves part or all
of the window unverified. Check coverage before using an empty result as
evidence that something never happened.

For example, the response below means the node searched heights 120
through 150 and found no matching events.

```json
{"events":[],"eventsNextCursor":null,"eventsRange":[{"minHeight":120,"maxHeight":150}]}
```

### Query Transactions and Events Together

```bash
nibiru q search --node "$RPC" --gql '{
  receipts: txs(where: {height: {gte: 132, lte: 132}}) {
    nodes { hash code }
    totalCount
  }
  blockEvents: events(where: {height: {gte: 132, lte: 132}, phases: [END_BLOCK]}) {
    nodes { phase type }
    nextCursor
    coverage { minHeight maxHeight }
  }
}'
```

The top-level keys are `receipts`, `receiptsTotalCount`, `blockEvents`,
`blockEventsNextCursor`, and `blockEventsRange`. The CLI makes one RPC call
per root field. An alias becomes the prefix for that field's page metadata.

## Stream Live Events

Watch the next blocks with a height and timestamp on each line.

```bash
nibiru q search --node "$WS" --gql 'subscription {
  events(blocks: true) { height time events { type } }
}'
```

To follow fills and cancellations for one trader, pass the address as a
variable and use one entry per event type in `any`.

```bash
TRADER=nibi1REPLACE_WITH_TRADER_ADDRESS
nibiru q search --node "$WS" \
  --variables "$(jq -nc --arg trader "$TRADER" '{trader: $trader}')" \
  --gql 'subscription TraderOrders($trader: String!) {
    events(blocks: true, any: [
      {type: "wasm-sai/perp/market_order_filled",
       attributes: [{key: "trader", eq: $trader}]}
      {type: "wasm-sai/perp/market_order_cancelled",
       attributes: [{key: "trader", eq: $trader}]}
    ]) {
      height time events { phase txHash event }
    }
  }'
```

Any entry can match, and all conditions within an entry apply to the same
event. An event that matches more than one entry appears once. Omit
`blocks: true` to receive frames only when events match. Live filters accept
no height bounds. The CLI writes one JSON object per frame until Ctrl-C or
disconnect. Here are two example lines.

```jsonl
{"height":151,"time":"2026-12-10T00:00:00Z","events":[]}
{"height":152,"time":"2026-12-10T00:00:01Z","events":[{"phase":"END_BLOCK","txHash":null,"event":{"wasm-sai/perp/market_order_filled":{"trader":"nibi1..."}}}]}
```

Transaction matches can arrive in separate frames at the same height, with
`time: null`. After a disconnect, resubscribe and search the gap from the
last processed height with a small overlap. Reuse the live selectors as
separate historical `events` filters, verify coverage, and deduplicate by
`height`, `phase`, `txIndex`, and `eventIndex`.

[ADR 112 explains the storage and subscription design](https://github.com/SaiDotFun/nibiru/blob/main/bft/docs/architecture/adr-112-indexed-event-search-and-live-filters.md).
