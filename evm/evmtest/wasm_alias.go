package evmtest

import _ "embed"

// WasmAliasRegistryFixture is the registry built for chain integration tests.
//
//go:embed testdata/wasm_alias_registry.wasm.gz
var WasmAliasRegistryFixture []byte
