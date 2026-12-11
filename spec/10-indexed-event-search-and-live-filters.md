# ADR 10. Indexed Event Search and Live Event Filters

- Status: Accepted and implemented
- Code scope: Nibiru CLI, BFT JSON-RPC, event and transaction indexes, and the live event bus
- Source of truth: the [CLI schema](../x/cli/impl/query_search.graphqls), [event store](../bft/state/eventsearch/store.go), and [WebSocket RPC](../bft/rpc/core/events.go)

Implementation PRs. [Indexed search](https://github.com/SaiDotFun/nibiru/pull/2968) · [Event objects](https://github.com/SaiDotFun/nibiru/pull/2974) · [Live filters](https://github.com/SaiDotFun/nibiru/pull/3013)

## Context

A transaction lookup answers what landed and how the transaction executed.
A historical event lookup answers which event was emitted and where it
occurred in the block. Some events, such as Sai fills emitted during
end-block processing, have no transaction hash. Clients also need to follow
new events without downloading the full block or transaction payload for
each match. That matters when watching several kinds of activity for one
trader.

## Decision

Keep the transaction index for transaction results. Build a separate index
over retained ABCI block results for historical event lookups. Report the
height ranges covered by this index alongside results. For live traffic, run
structured selectors against the event bus and return only matching events,
with optional block ticks.

Keep BFT JSON-RPC as the node interface. The CLI embeds a GraphQL schema to
express filters, field selection, and variables locally. The three operations
map to `tx_search`, `event_search`, and WebSocket `subscribe`. Clients can use
the corresponding JSON-RPC methods directly. [CLI schema](../x/cli/impl/query_search.graphqls) · [RPC reference](../bft/rpc/openapi/openapi.yaml)

## Detailed Design

### On-Disk Indexes

With the KV transaction indexer, the node opens `tx_index.db` under its data
directory. Transaction hashes map to protobuf-encoded transaction results.
Secondary keys map heights and indexed event attributes to hashes. A
structured transaction filter can require multiple event groups in a
transaction. Each group matches a single transaction event and can only
search attributes marked for indexing. [Transaction KV implementation](../bft/state/txindex/kv/kv.go) · [Structured transaction filter](../bft/state/txindex/kv/search_filter.go)

The historical event index uses its own database, `event_search_v1.db`, under
the same data directory. The node uses its configured database backend for
both, which defaults to Pebble for the Nibiru node. The event index stores
every event from the indexed block results as a JSON value. Each versioned
data key ends in the event position, encoded as
big-endian height, one phase byte, big-endian transaction index, and
big-endian event index. The phase byte orders begin-block, transaction, and
end-block records within a height. The transaction index part of the key is
zero for both block phases. Each event value's attribute array retains the
stored values, including repeated keys.

Secondary keys encode the event type, attribute name, attribute name plus
exact raw value, or attribute name plus decoded JSON string. Each ends in the
same event position. The reader chooses one prefix from the filter. It
prefers the first exact-value condition, then the event type, then attribute
presence. With none of those, it scans event records in the selected height
range. It fetches the event and checks the full filter so all
conditions apply to that occurrence. The response projects the attributes
into an object using the first stored value for each key. [Event store](../bft/state/eventsearch/store.go) · [Search implementation](../bft/state/eventsearch/search.go) · [Event object projection](../bft/state/eventsearch/object.go)

### Indexing and Pagination

The node catches up from retained committed ABCI results. It writes the
events, secondary keys, and coverage for each height in one database batch.
A covered height can have zero events. Missing or unreadable results leave
gaps. The node can still index transaction events from retained results
without the original block body, in which case the transaction hash is
unavailable. A node configured to discard ABCI responses does not start this
index. The historical index can lag the chain head as it catches up. [Node event index lifecycle](../bft/node/event_search.go)

The event reader returns matches in block execution order. Its opaque
cursor records the last returned position, the first page's upper height,
and fingerprints of the filter and covered intervals. Continuations keep the
upper height fixed, so normal appends do not enlarge the search. A change to
coverage inside the search window invalidates continuation. Clients check
coverage independently of the number of matches. Transaction search uses
page numbers and a total count.

### Live Filters and Compatibility

A structured subscription keeps its filter and routing key in memory for
the WebSocket connection. The node does not persist the request document or
filter to either index. The event bus prefilters notifications. The
subscriber then checks each event against the selectors. Any selector
can match, and every condition in that selector applies to the same event.
One event appears once even if several selectors match. A block tick can
carry matching block-phase events or an empty array. Transaction events
arrive in their own matching frames. There is no persisted live cursor or
replay buffer. Clients use historical search to recover missed data.
[Live filter](../bft/state/eventsearch/live.go) · [Subscription RPC](../bft/rpc/core/events.go)

Raw WebSocket string subscriptions deliver the existing full payload by default.
They also accept `OR` and parentheses. `AND` binds more tightly than `OR`.
For example, replace `nibi1...` with a trader's address in this WebSocket
`subscribe` request.

```json
{
  "jsonrpc": "2.0",
  "method": "subscribe",
  "id": 1,
  "params": {
    "query": "tm.event='NewBlockEvents' AND (wasm-sai/perp/market_order_filled.trader='nibi1...' OR wasm-sai/perp/market_order_cancelled.trader='nibi1...')"
  }
}
```

The indexed `tx_search` and `block_search` string queries still accept
AND-only conditions. An OR expression in a live string subscription does
not change that contract. The CLI's GraphQL live operation uses the
structured filter, where `any` expresses OR across event selectors.

## Alternatives and Consequences

- One full-payload subscription per event type also works for older clients.
  Combining them with OR reduces the number of subscriptions, but each
  frame still contains the full payload. Structured frames reduce both the
  number of subscriptions and the amount of data sent.
- Scanning raw block results per historical query would avoid an extra
  index. The dedicated index spends disk space and backfill time to make
  repeated lookups by type and attribute practical. Coverage tells clients
  where that index can answer.
- Putting GraphQL on the node would add another server API. Keeping it in
  the CLI reuses the existing RPC transport, and the node continues to send
  the RPC result shape even when the caller selects fewer CLI output fields.

For transaction lookups, event phases, cursor pagination, and live JSONL
examples, see the [CLI search guide](../docs/dev/cli/search.md).
