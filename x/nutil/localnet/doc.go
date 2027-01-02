/*
Package localnet provides test helpers for connecting Go tests to an already-
running Nibiru localnet.

This package does not start or manage an in-process chain. Instead, it assumes a
local validator has already been bootstrapped, typically by
"x/cli/localnet.sh", and exposes the fixed localnet contract that the
test suites in this repository rely on:

  - chain ID: "nibiru-localnet-0"
  - Tendermint RPC: "http://localhost:26657"
  - EVM JSON-RPC: "http://127.0.0.1:8545"
  - node home: "~/.nibid"
  - keyring backend: "test"
  - validator key name: "validator"
  - default tx fees: "1000unibi"
  - default tx gas: "5000000"

NewCLI builds a live Ethereum JSON-RPC client and `client.Context` against that
localnet, using the known validator key from the local test keyring. The
returned CLI value bundles:

  - query and tx command execution through Cobra handlers
  - block and tx wait helpers for delivered-state assertions
  - the live client.Context and tx defaults used by CLI-oriented tests
  - a local value of type `jsonrpc.Backend` for direct backend method calls
  - typed implementations from package `jsonrpc` for the `eth`, `net`, and
    `debug` namespaces
  - an `ethclient.Client` for Ethereum JSON-RPC assertions

This helper is used by suites that exercise CLI, SDK, and Ethereum RPC behavior
against the running localnet instead of starting a fresh testnetwork.Network.
Because the underlying chain is persistent, callers should treat localnet state
as long-lived, create fresh per-test actors when needed, and avoid assumptions
that require a clean genesis on every run.

NewCLI signs with the validator, which every test process shares, so its
transactions take a file lock until delivery. Tests that do not need the
validator's authority should sign as their own accounts:

	accounts, err := cli.NewAccounts(4, coins)
	hash0, err := accounts[0].Broadcast(cmd0, args0)
	hash1, err := accounts[1].Broadcast(cmd1, args1)
	results, err := cli.WaitForTxs(hash0, hash1)

Each account is a CLI, so ExecTxCmd and ExecTxBatch work on it too. Only the
funding transaction takes the validator lock.

A typical flow is:

 1. gate the suite with nutil.EnsureLocalBlockchain()
 2. call localnet.NewCLI()
 3. use ExecQueryCmd(...) and ExecTxCmd(...) for in-process CLI handlers
 4. ExecTxCmd already waits for delivery. Use WaitForTx for a separately
    broadcast hash. Wait for a block only when the height itself matters.
 5. use EthRpcBackend or EvmRpcClient when the suite also needs direct backend
    or Ethereum JSON-RPC access
*/
package localnet
