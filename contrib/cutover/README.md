# Cutover State Export

Run the fixture from the repository root to write JSONL to stdout.

```sh
GOMAXPROCS=3 go run -p 3 ./contrib/cutover/cmd/fixture -height 1
GOMAXPROCS=3 go run -p 3 ./contrib/cutover/cmd/fixture -height 2
```

The fixture creates two distinct commits in an in-memory SDK multistore.
The Go function `cutover.Export` takes an already loaded SDK root multistore,
a positive committed height, and a list of IAVL store names. Keep the source
quiescent during export. The function opens immutable views and iterates one
store at a time. Opening a persistent snapshot and mounting its application
stores still need runtime wiring. The fixture command accepts no database path.

## JSONL Version 1

Each record occupies one UTF-8 JSON line and ends with LF, including the last
line. The stream contains one header, zero or more entries, then one footer.

```jsonl
{"type":"header","version":1,"height":1,"stores":["bank","empty","wasm"]}
{"type":"entry","store":"bank","key":"AP8=","value":"/wA="}
{"type":"entry","store":"bank","key":"/w==","value":"AP8K"}
{"type":"entry","store":"wasm","key":"gA==","value":""}
{"type":"footer","entries":3,"sha256":"88216f5a11501927463b336c2efdd4f79004231dd3b5bab6859adc371a7ec461"}
```

- The header field `height` is the selected positive signed 64-bit integer.
  Field `stores` lists the selected UTF-8 store names, including stores with
  zero entries. Names are unique and sorted lexicographically by UTF-8 bytes.
  The writer rejects duplicate names.
- Each entry names a selected store. The writer groups entries in header
  order and sorts keys within each store lexicographically by raw bytes.
  Fields `key` and `value` use RFC 4648 standard Base64 with padding where
  required. Empty bytes encode as the empty string.
- Footer field `entries` is the unsigned 64-bit number of entry lines. Field
  `sha256` is the 64-character lowercase hexadecimal SHA-256 of the exact
  header and entry bytes, including each LF and excluding the footer. Compute
  the digest over the original input bytes before JSON reserialization. This
  digest checks transport integrity only.

Discard the output if export returns an error. Readers should require a
complete footer, a matching count and digest, and EOF after the footer line.

## Validate the Stream in Rust

Run the Go fixture and pipe its output into the independent Rust reader.

```sh
set -o pipefail
go run ./contrib/cutover/cmd/fixture -height 1 | cargo run --locked -q -p cutover-reader -- -
```

The reader reports the height, number of entries, and verified transport digest.
Pass height 2 to exercise a different committed snapshot.
