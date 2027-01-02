package gov

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-gov artifact.
const ContractWasmSHA256 = "4406c250c39c7b3f55133eb110e5f33cce8a40af3d2e49a93a158f16f5a9f182"

//go:embed x_gov.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-gov: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-gov Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
