package gov

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"sync"

	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the SHA-256 of the uncompressed x-gov Wasm.
const ContractWasmSHA256 = "5b4d6896475153dd53a5abf096f6c513bfa49df5709f0873cb7a0a38e49ff7ad"

// ContractWasmSourceRevision identifies the source used to build the artifact.
const ContractWasmSourceRevision = "a63a70d3aa223d64e2c64e55b1a60e5b9b145fcb"

// Built with Rust 1.86.0 for wasm32-unknown-unknown and -C link-arg=-s.
// The native build uses --remap-path-prefix to map the workspace to /code
// and its Cargo registry to /usr/local/cargo/registry. Optimized with
// Binaryen 116 wasm-opt -Os and packaged with gzip -9 -n.
//
//go:embed x_gov.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	r, err := gzip.NewReader(bytes.NewReader(contractWasmGz))
	if err != nil {
		panic(fmt.Errorf("x-gov embedded gzip: %w", err))
	}
	defer r.Close()

	code, err := io.ReadAll(io.LimitReader(r, int64(wasmtypes.MaxWasmSize)+1))
	if err != nil {
		panic(fmt.Errorf("x-gov embedded Wasm: %w", err))
	}
	if len(code) > wasmtypes.MaxWasmSize {
		panic(fmt.Sprintf("x-gov embedded Wasm exceeds %d bytes", wasmtypes.MaxWasmSize))
	}
	return code
})

// ContractWasm returns a copy of the optimized contract bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
