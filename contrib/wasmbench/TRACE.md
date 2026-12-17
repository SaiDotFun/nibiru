# Wasm Replay Trace

Each line in a `wbb/vm-call/v1` JSONL file describes one call into
libwasmvm. Lines follow call start order. The Go test writes one file for
the measured sweep, with artifacts in a sibling `wasm/` directory. Each
artifact is named `<sha256>.wasm`.

| Field | Meaning |
| --- | --- |
| `schema` | Literal `wbb/vm-call/v1`. |
| `id` | Zero-based call index. |
| `parent` | Enclosing VM call index for a synchronous smart query, or null. A contract call dispatched from a returned submessage starts a separate root. |
| `checksum` | Lowercase hexadecimal SHA-256 of the exact Wasm input. |
| `entry` | `instantiate`, `execute`, `sudo`, `query`, `reply`, or `migrate`. |
| `env`, `info`, `msg` | Bytes passed to the VM, as standard padded Base64. `info` is null for entry points without a sender. |
| `gas_limit` | VM call limit in Wasm gas. |
| `prefix_len` | Contract namespace length in the metered SDK store. Store key lengths include this prefix when charging gas. |
| `storage` | Full local pre-state as an array of Base64 key/value pairs with the namespace removed. |
| `queries` | Callback requests and results in the order issued by this call. |
| `response` | Base64 of the raw VM response, including a contract-level error envelope if present. Null on VM failure. |
| `error` | The VM failure string, or null when the VM returned bytes. |
| `host_error` | Error surfaced by the Go binding, when present. |
| `wasm_internal_gas`, `wasm_external_gas` | Raw VM gas report before Go decodes the response. |
| `deserialize_gas` | Additional Wasm gas Go charges for decoding the response. |
| `go_ns` | Inclusive VM wall time inside the instrumented trace, in nanoseconds. |

Each object in `queries` has a `request` containing the decoded request
as JSON, a `response` with the Go `QuerierResult` envelope, the callback
`gas_limit` and `gas_used` in Wasm gas, and a `child` call index or null.
The replay compares the decoded query objects and checks response bytes at
the VM boundary. A smart query runs its child VM call and uses the child's
result. The replay uses the trace response for external modules. It
rejects Wasm query variants without a runnable child, such as metadata
queries.

The recorder reads the active cache context at call entry. Each Rust call
gets its own copy of that snapshot. A write made before a smart query is
visible in the child's snapshot only if Go exposed it through that query
context. Later snapshots use the state visible in their own Go contexts.

Trace wall time includes recorder work performed by nested calls and
callbacks. Use the timed Go samples for host comparisons.
