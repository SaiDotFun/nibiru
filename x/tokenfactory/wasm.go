package tokenfactory

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-tokenfactory artifact.
const ContractWasmSHA256 = "bb59229d00d3ff6de52dbe32b982f9d9b9c7e3192b7b2ee9308c513bc103c542"

//go:embed x_tokenfactory.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-tokenfactory: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-tokenfactory Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
