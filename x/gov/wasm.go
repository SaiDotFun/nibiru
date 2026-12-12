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
const ContractWasmSHA256 = "07ab2a37229ec1ae306d9ba98ab672c0041d511d6d7d054827fc65239a7c89a0"

// ContractWasmSourceRevision identifies the source used to build the artifact.
const ContractWasmSourceRevision = "9034fdf0dce47fc5afe2daaed540403514514b54"

// Built by the pinned linux/amd64 optimizer in Actions run 48725214238.
// The job checked out merge commit d2aa8cac91b821e671a0292f856bc0aa96cac5c2.
// Packaged with gzip -9 -n.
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
