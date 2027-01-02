# Nibiru repository specifications

This directory contains durable technical records for contributors and
maintainers of this repository. It is part of the public source tree, but it
is not part of the Nibiru website documentation.

## File conventions

- A directory `README.md` explains the code in that directory. Keep local
  setup, commands, and architecture close to the code they describe.
- A numbered `NN-*.md` specification records a topic that crosses directories
  or needs a durable source of truth. Do not renumber an existing file.
- Each specification identifies its status, code scope, and the code, script,
  or workflow that establishes its behavior.

## Initial specifications

- [01. Building Nibiru from source](./01-building-nibiru-from-source.md)
- [02. Chaosnet](./02-chaosnet.md)
- [03. Releasing Nibiru](./03-releasing-nibiru.md)
- [04. Rust contract workspace](./04-rust-contract-workspace.md)
- [05. Publishing coupled Rust crates](./05-publishing-coupled-rust-crates.md)
- [06. Sai Pulse block-hook integration](./06-sai-pulse.md)
- [07. Protobuf state breaks](./07-protobuf-state-breaks.md)
- [08. Contract-owned upgrades](./08-contract-owned-upgrades.md)
- [09. Event attribute keys and Wasm compatibility](./09-event-attribute-keys.md)
- [10. Indexed event search and live event filters](./10-indexed-event-search-and-live-filters.md)
- [11. CW3 Flex Multisig 3.0](./11-cw3-flex-multisig-v3.md)

## Accepted Decisions

- [16. Keep machine failures out of transaction results](./16-machine-failures.md)

## Proposed Decisions

- [12. When is a module retired?](./12-module-retirement.md)
- [13. Which parts of the Cosmos SDK should Nibiru own?](./13-sdk-ownership.md)
- [14. When does an X contract take over a module?](./14-x-contract-activation.md)
- [15. Why retire IBC in a separate upgrade?](./15-ibc-retirement.md)
