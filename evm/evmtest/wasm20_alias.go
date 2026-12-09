package evmtest

import _ "embed"

// Wasm20AliasRegistryFixture is the registry built for chain integration tests.
//
//go:embed testdata/wasm_20_registry.wasm.gz
var Wasm20AliasRegistryFixture []byte
