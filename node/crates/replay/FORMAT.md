# Trace Format

A trace is a directory that holds what a Go node did, for `nibiru-node-replay`
to repeat on another application.

- `state.jsonl`: every record at the height before the first block, as
  `contrib/cutover` writes it. Absent when the trace starts at genesis.
- `trace.bin`: frames. A frame is a kind byte, a big-endian `u32` length and
  the payload, as in `search/export`.

| Kind | Payload |
| --- | --- |
| `I` | `RequestInitChain`. Only in a trace that starts at genesis. |
| `i` | `ResponseInitChain` |
| `B` | `RequestFinalizeBlock` |
| `R` | `ResponseFinalizeBlock` |
| `W` | Net writes of one phase |
| `.` | The last height as a big-endian `u64`. Without it the trace was cut off. |

ABCI messages are the protobuf messages of `proto/tendermint/abci`.

Genesis is `I`, `W` and `i`. Each block is `B`, one `W` for each phase that
wrote, and `R`.

A `W` payload is the phase as a big-endian `u32`, then its writes in order of
store and key. Phase 0 is everything before the transactions (or genesis),
phase `n` is transaction `n - 1`, and the phase after the last transaction is
the end of the block. A write is:

```text
store length  u8,      store name
key length    u32 BE,  key
present       u8       0 for a deleted record, else 1
value length  u32 BE,  value      only if present
```

Only persistent stores appear. A write that leaves a record as it was does not
appear, so the writes of a block turn the state before it into the state after.
