package types

// ValidatorBuildQuery asks a standalone app whether it can back a mainnet
// validator. A compatible app returns its compiler in ResponseQuery.Value.
const ValidatorBuildQuery = "/nibiru/mainnet-validator-build/v1"

// MainnetWasmCompiler must change with the release build at compiler activation.
const MainnetWasmCompiler = "singlepass"
