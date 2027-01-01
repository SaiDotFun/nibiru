---
order: 4
title: "Dev Gas (Retired) | Nibiru"
description: >-
  The devgas module shared contract execution fees with smart contract
  developers. Nibiru retired it.
---

# Dev Gas (Retired)

Module `devgas` is retired. It paid a contract's deployer a share of the gas
fees on transactions that called the contract. Zero-gas transactions pay no
fee, so there is nothing to share.

The retirement upgrade removes the store, CLI commands and RPC endpoints.
Use a node with the historical binary and state to query earlier heights.
New nodes still decode devgas messages in old transactions and proposals.
