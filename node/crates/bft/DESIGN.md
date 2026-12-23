# Nibiru BFT in Rust

This is the design for moving `bft/` from Go to Rust. The Go code is the
reference. A Rust crate is finished when a test compares it with that code:
recorded bytes, a live Go peer, or the same requests to both.

## Decision: Port Our Engine

We port the engine in `bft/` instead of building on another Rust engine.

`bft/` is CometBFT v0.38.27 plus our own changes: a commit wait that the
application sets for each block, a stricter median time, and block sync fixes. It
speaks ABCI 2.0, so blocks run through `FinalizeBlock`.

The choice comes down to how validators switch. With the same blocks, votes and
peer messages, they can switch one at a time and switch back. With any other
engine, they all have to switch at one height.

- **Malachite 0.9.0** (`arc-malachitebft-core-consensus`) has a specified
  Tendermint core, a log and sync. Its README calls it unaudited alpha
  software. It has its own vote, proposal and network formats, no mempool and
  no ABCI. We would still write the mempool, evidence, state sync, RPC and
  application calls, and lose the gradual switch.
- **Commonware** is not Tendermint. It costs the same as Malachite, and the
  safety argument changes too.
- **tendermint-rs** has types, a light client and a secret connection, but no
  engine. Its types follow upstream and lack our fields, so we generate ours
  from `bft/proto`. It is useful as a second opinion in tests.

The parts that decide safety are small. `consensus/state.go` is 2,666 lines, and
much of that is logging, metrics and events. The larger work is the peer,
sync and storage code, which any engine without our formats would also need.

## What Must Match Go

Everything another node or an operator can see stays the same.

| Item | Rule |
| --- | --- |
| Block, header, vote and proposal | Same protobuf bytes, hashes and sign bytes |
| Block parts | 65,536 bytes each, same Merkle proofs |
| Proposer order | Same priorities after every update |
| Block time | Weighted median of the last commit. Accept the older median too, as `state/validation.go` does |
| Signatures | Ed25519 with ZIP-215 rules |
| Peer handshake | Same secret connection, `NodeInfo`, block protocol 11 and P2P protocol 8 |
| Peer messages | Same channels, 1,024-byte packets, and size limits |
| ABCI socket | Same framing and order of calls on each of four connections |
| `priv_validator_key.json`, `priv_validator_state.json`, `node_key.json` | Same files, so a validator keeps its key and its last signature |
| Remote signer | Same `privval` messages |
| Consensus log | Same records, so tests can replay a log that Go wrote |
| JSON-RPC | Same methods and JSON. The `rpc` crates own this |

Channels: peer exchange `00`, consensus `20` to `23`, mempool `30`, evidence
`38`, block sync `40`, state sync `60` and `61`.

Databases do not match. A Rust node uses its own redb files and joins by block
sync or state sync. Archive history stays on Go nodes.

Left out, because no Nibiru chain uses them:

- Validator keys other than Ed25519. Mainnet's `pub_key_types` lists only
  `ed25519`. Reject another type at genesis and in parameter and validator
  updates, with an error that names it.
- The no-op mempool, the Go fuzzing connection, and the old `replay` commands.

Vote extensions are off on mainnet, but the parameters can turn them on.
The port includes them so that a parameter change cannot split the chain.

## Crates

Folders are `node/crates/bft-NAME` and packages are `nibiru-bft-NAME`. This crate
is `nibiru-bft`.

| Crate | Holds | Uses |
| --- | --- | --- |
| `proto` | Generated messages, including ABCI | |
| `crypto` | Keys, verification, addresses, secret connection | proto |
| `types` | Blocks, votes, validator sets, Merkle, `State`, parameters | proto, crypto |
| `consensus` | The state machine and vote sets | types |
| `nibiru-bft` | Traits between the crates below | types |
| `wal` | Consensus log, file signer, remote signer | nibiru-bft |
| `state` | Block and state stores, block executor, ABCI client | nibiru-bft, `node-abci` |
| `mempool`, `evidence` | Pools and their gossip | nibiru-bft, p2p |
| `p2p`, `pex` | Peers, multiplexing, discovery | proto, crypto |
| `reactor` | Consensus driver and gossip | consensus, state, wal, p2p |
| `blocksync`, `light`, `statesync` | Catching up | state, p2p |
| `sim` | Seeded network of state machines | consensus |
| `node` | Assembly and the binary | all |

A trait goes in `nibiru-bft` only when two crates must build without each
other. Everything else is a concrete type in the crate that owns it.

Rust types hold valid values. Conversion from protobuf is `TryFrom` and does what
Go's `ValidateBasic` does, so no later code meets an unchecked message.

## Threads

One operating system thread runs consensus. It owns the state machine, the
executor, the signer and the log. Their functions block, as the `Application`
trait does. Go does the same work in one goroutine.

Peers, timers and RPC run on Tokio. They reach the consensus thread through two
bounded queues: one of 1,000 messages from peers, and one for timeouts and RPC.
The consensus reactor waits for room in the first. The thread's own proposals and votes go
in a local queue that it empties first.

After each step the thread publishes an `Arc<RoundState>`. Gossip tasks read the
newest one and wake on a change. Go copies this state every 100 microseconds and
sleeps between checks. Waking on change needs no protocol change.

## State Machine

```text
fn step(&mut self, now: Time, input: Input) -> Result<Vec<Action>, Halt>
```

`step` has no clock, disk, network or randomness. The same inputs give the same
actions, so tests, the simulator and log replay use the code that runs live. The
types are in `bft-consensus/src/api.rs`, and that file is the contract.

Go calls the application and the signer in the middle of a transition. In Rust
those calls are actions, and their answers are inputs. Go already sends its own
proposals and votes back to itself through a queue, so the port adds
answers only for the calls marked with a star.

| Go call | Action | Answer |
| --- | --- | --- |
| `createProposalBlock`, `SignProposal` | `CreateProposal` | `Proposal`, then each `BlockPart` |
| `ValidateBlock`, `ProcessProposal` | `CheckProposal` | `ProposalChecked` * |
| `ExtendVote`, `SignVote` | `SignVote` | `Vote` |
| `VerifyVoteExtension` | `VerifyExtension` | `ExtensionVerified` * |
| `SaveBlock`, `ApplyBlock` | `Commit` | `Committed` * |
| `cmttime.Now` | none | Argument `now` |

Rules for the driver:

1. Write a proposal, part, vote, claim of +2/3 votes or timeout to the log before
   `step`. For our own messages, sync the log to disk first, so we never act on a
   vote that a crash could erase.
2. Do the actions in order. A signer that has signed a precommit refuses an
   earlier prevote, so order is part of safety.
3. Sync the log before every signature. After a crash, replay then reaches the
   same request and the signer returns the same signature.
4. Give `step` no peer messages between `Commit` and `Committed`.
5. If signing fails, log it and go on. The validator misses that vote.
6. Validate the block before signing a precommit for it and before `Commit`. If
   it is invalid, stop the node: more than two thirds voted for a bad block.
7. Answers are not logged. Replay does the actions again, and the signer's state
   file prevents a second, different signature.
8. Every input that changes the machine is in the log, peers' claims of +2/3 votes
   too, so a replay reaches the same lock. Drop a message that the log cannot
   take. Three kinds of input are not logged: answers, which the replay asks for
   again, `Start`, and `TxsAvailable`, which only starts a proposal.
   When round 0 starts without its timeout (`skip_timeout_commit`), log that
   timeout, so a replay starts the round at the same place.

`Commit` does these steps in this order, and each may be the last before a
crash: save the block and the commit we saw, sync an end-of-height record to the
log, run `FinalizeBlock`, save its response, call the application's `Commit`,
save the new state.

If more than two thirds of prevotes arrive before the proposal, the node checks
the proposal, signs its prevote and then its precommit, as Go does. The driver
keeps this order: it answers `CheckProposal` before it takes the next input. In
a driver that takes prevotes during the check, the precommit could come first,
and then the prevote is not sent.

Peer votes are checked inside the vote set, after the duplicate check, so a
repeated vote costs no signature check.

## Restart

Three heights can differ after a crash: the application's, the block store's and
the state's. The state is never ahead of the block store, and the block store is
at most one ahead of the state.

| Store | Application | Action |
| --- | --- | --- |
| Equals state | Equals store | Compare the app hash and go on |
| Equals state | Behind | Run the missing blocks on the application only |
| State + 1 | Behind state | Run the missing blocks, then apply the last one in full |
| State + 1 | Equals state | Apply the last block in full |
| State + 1 | Equals store | Apply the last block from the saved response, without calling the application |

Any other combination is an error that stops the node. At application height
0, call `InitChain` first. Then replay the log from the last end-of-height
record. The commit wait comes from the saved state or, if missing there, from
`Info`.

## Execution

The executor in `state` calls `nibiru_node_abci::Application`. The Rust
application implements it in process. An ABCI client in `state` implements it
for a Go application in another process.

The executor takes the transaction pool's lock before `FinalizeBlock` and holds
it until the pool has been updated after `Commit`. Otherwise `CheckTx` would run
against state that the block is changing.

After the state is saved, the executor sends an `Arc<CommittedBlock>` to
subscribers. A slow subscriber misses blocks and reads them from the store.
Consensus never waits for it.

## Peers

Each protocol registers its channels with the switch in `bft-p2p` and gets one
bounded queue of events. For each connection it reads `Up`, then the messages in
order, then `Down`. A node that connects again does so after its `Down`.

While the queue is full, the connection reads nothing more and TCP slows the
sender. Go gets the same effect by blocking in `Receive`. A reactor task must
therefore not wait for a peer: it uses `try_send`, or a task per peer that ends
with the connection.

The reactor decodes the bytes. An invalid message disconnects the peer. An
unknown message kind on the vote channels is ignored, which leaves room for new
kinds.

Every queue, map and buffer that a peer can fill has a limit, and the limit is a
named constant beside it. Length prefixes are checked before allocation. Counts
of votes, parts and evidence are checked before decoding the items.

## Dependencies

| Need | Crate | Why |
| --- | --- | --- |
| Async I/O | `tokio` | |
| Protobuf | `prost` 0.12, `protox` to compile | The version `nibiru-std` uses; no `protoc` |
| Signatures | `ed25519-consensus` | ZIP-215 rules and batch checks, as in Go |
| Secret connection | `x25519-dalek`, `chacha20poly1305`, `hkdf`, `merlin` | The same algorithms as `p2p/conn` |
| Storage | `redb` | Rust only, with atomic transactions |
| RPC server | `axum` | Used by the `rpc` crates, not here |

`tonic` is not needed. ABCI uses the socket protocol and peers use their own
framing.

## Rollout

Each step has a test that must pass before the next.

1. **Follow.** A Rust full node follows a localnet of Go nodes. Every block hash,
   app hash, results hash and validator hash is equal.
2. **Restart.** Kill it at each step of `Commit`. It recovers and continues.
3. **Vote.** One Rust validator with three Go validators. All four sign, and each
   implementation accepts the other's proposals.
4. **Mix.** Two and two, with delays, partitions and restarts. The `sim` crate
   covers the same faults with thousands of seeds.
5. **Testnet full nodes,** then testnet validators.
6. **Mainnet full nodes,** then validators one at a time. Keep Rust below one
   third of voting power until it has run through an upgrade and a restart. A
   fault that stops every Rust validator then cannot stop the chain.

Steps 1 to 6 also work with the Go application, over its ABCI socket
(`--transport socket`). The engine can then replace the Go one before the Rust
application is ready.

The Rust engine cannot open the Go engine's databases. An engine with an empty
block store expects an application at height 0, so it cannot start on a home
directory that Go has used. To switch a validator:

1. Start the Rust node in a new home, without the validator key. It gets a
   snapshot from peers and follows the chain.
2. Stop the Go node and make sure that it cannot start again.
3. Move the validator key and `priv_validator_state.json` to the new home. The
   state file prevents a second signature for a height that Go has signed.
4. Restart the Rust node.

Switching back moves both files the other way. An archive node also needs its
old blocks, imported from an export of the Go block store.

The build check in `node/mainnet_build.go` also applies to a Rust validator
before it may sign on mainnet.

## Later Improvements

These work with Go peers and need no upgrade height:

- Gossip that wakes on change instead of sleeping.
- Checking signatures of a block's votes in parallel during block sync.
- New peer messages on a new channel, used when both sides list that channel.
- Running `FinalizeBlock` early on a proposal, and dropping the result if
  another block wins.

These change what a valid block or vote is. Every validator must switch at one
height:

- Block time chosen by the proposer instead of the median.
- One combined signature for a commit, which needs other validator keys.
- Dropping the older median rule. This also needs a height below which block
  sync still accepts it.
- Smaller commits, larger or fewer parts, or a different part hash.
- Block rules in `ProcessProposal`, such as transaction lanes.

None of them starts before every validator runs Rust. Changing the rules in
two implementations at once doubles the work and the risk.

## Tests

- **Vectors.** Small Go programs beside each crate write bytes and hashes from
  our code. The files are checked in with the program.
- **Go state machine cases.** The 41 tests in `consensus/state_test.go` become
  tables of inputs and expected actions.
- **Recorded logs.** The Rust state machine replays a log from a Go validator and
  must ask for the same votes.
- **Live Go peers.** Handshake, each channel, and block sync in both directions.
- **Simulation.** Two different blocks never commit at one height with less than
  one third faulty, and blocks resume after the network heals.
- **Fuzzing.** Every decoder that reads peer bytes.
