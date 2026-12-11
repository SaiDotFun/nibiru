# Cutover Export Reader

Run from the repository root with Rust 1.95. Pass a file path, pass `-` for
stdin, or omit the argument to read stdin.

```sh
cargo run --locked -j 3 -q -p cutover-reader -- export.jsonl
cargo run --locked -j 3 -q -p cutover-reader -- - < export.jsonl
```

On success the CLI prints one JSON object with `height`, `entries`, and
`sha256` after verifying the footer and reaching EOF. Validation errors go
to stderr and produce a nonzero exit status.

The reader accepts v1 exports with one UTF-8 JSON object per line, an LF
after every record, and EOF immediately after the footer. It rejects unknown
or duplicate fields. The digest covers the original header and entry bytes,
including their LF terminators. Store names sort by UTF-8 bytes, and keys
sort by decoded bytes within each store. The key and value fields use
standard padded Base64.

## Limits

Each record, including its LF, may occupy at most 64 MiB. Height and entry
count must fit in unsigned 64-bit integers. The reader retains the declared
stores, the previous key, and buffers for the current record. The CLI
validates the export format and its checksum.

The library function `read_export` passes borrowed, decoded entries to its
callback as it reads them. A callback can receive a prefix of an export that
later fails validation. Commit any effects that depend on a valid export
only after `read_export` returns success.

Run the fixture tests with command `CARGO_BUILD_JOBS=3 just rust test cutover-reader`.
