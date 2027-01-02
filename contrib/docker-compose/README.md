# contrib/docker-compose

- [contrib/docker-compose](#contribdocker-compose)
  - [docker-compose-chaosnet](#docker-compose-chaosnet)
  - [Usage](#usage)
    - [Single validator node](#single-validator-node)
    - [Four validators](#four-validators)
    - [Single validator node + heartmonitor](#single-validator-node--heartmonitor)
    - [Other Commands](#other-commands)
  - [Services Overview](#services-overview)
    - [Nibiru node services](#nibiru-node-services)
    - [Heart Monitor Services](#heart-monitor-services)
  - [Reference Materials](#reference-materials)

## docker-compose-chaosnet

The [Compose file](./docker-compose-chaosnet.yml) runs a local Nibiru node,
optionally with Heart Monitor and GraphQL, or four validators on one chain.

## Usage

### Single validator node

```sh
just chaos up
```

### Four validators

```sh
just chaos up-multival
```

### Single validator node + heartmonitor

```sh
just chaos up-hm
```

### Other commands

- Command `just chaos down` stops every Chaosnet profile and preserves named
  volumes.
- Command `just chaos destroy` stops every Chaosnet profile and removes named
  volumes after confirmation.
- Command `just chaos logs` prints logs for every service. Command `just chaos
  logs-hm` prints logs for service `heartmonitor`.
- Commands `just chaos sh-nibiru-0` and `just chaos
  sh-go-hm` open service shells.
- Run command `just chaos` to list the full command group. Use Docker Compose
  directly for operations that the command group does not cover.

## Services Overview

### Nibiru node services

- `nibiru-0` runs the single-validator network.
- `nibiru-val-0` through `nibiru-val-3` share the multival genesis.

### Heart Monitor Services

- `heartmonitor-db`: A postgres database for the heart monitor.

- `heartmonitor`: An indexing solution that populates a DB based on events and
  block responses emitted from Nibiru nodes.

- `graphql`: GraphQL API for the heart monitor data. Used in the Nibiru web app
  and other off-chain tools.

Repository: [NibiruChain/go-heartmonitor](https://github.com/NibiruChain/go-heartmonitor).

## Reference Materials

- [Docker Compose file](https://docs.docker.com/compose/compose-file/03-compose-file/)
- [Docker Compose Specification](https://github.com/compose-spec/compose-spec/blob/master/spec.md)
