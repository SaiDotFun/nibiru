# Compare Wasm Compilers on Mainnet History

Run the comparator on Linux with two stopped homes at the same committed
height and app hash. The directories `singlepass/` and `cranelift/` beneath
`--bin-dir` each hold `nibid`, its shared library, and the E8 build manifest
beside the library. Configure both homes as non-signing full nodes with separate
P2P ports, persistent peers, transaction gossip disabled, and saved ABCI
responses. The launcher uses GoLevelDB for both nodes.

```sh
go build -o /tmp/history-replay ./contrib/wasmbench/history-replay
/tmp/history-replay \
  --bin-dir /path/to/bin \
  --singlepass-home /path/to/singlepass-home --singlepass-port 27667 \
  --cranelift-home /path/to/cranelift-home --cranelift-port 27677 \
  --reference https://rpc.nibiru.fi --log-dir /path/to/new-log-dir --seconds 10800
```

The launcher checks both build manifests and compiler symbols. It moves old
caches aside, starts each node with an empty cache, and verifies the two
loopback listener owners, the running executables, and the mapped Wasm
libraries using Linux procfs. The comparator starts its embedded launcher and
receives the verified session through a private pipe. Keep the two homes under
the launcher's exclusive control for the run.

File `session.json` records the shared baseline and process evidence. File
`replay.jsonl` contains one record per compiler and height. On a mismatch it
includes both saved RPC results. The launcher stops both nodes when the
comparator exits and keeps the node homes and logs.

At height `H`, execution commits to the header at `H+1`. The comparator
checks the hash of every reference header, the links between headers, and the
overlap between RPC batches. It trusts the reference operator for selecting the
canonical chain and for the advertised block metadata beyond the header hash.
Validating validator signatures is outside these checks.

Wasm failure counts cover direct Wasm messages, nested authorization messages,
Wasm-port IBC receive, acknowledgement and timeout messages, and transactions
with Wasm events. Failures that discard their events and reach Wasm through
other routes can be absent from these counts. An out-of-gas result counts as
either the SDK out-of-gas code or an otherwise failed Wasm result with an
out-of-gas log.
