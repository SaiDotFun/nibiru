package epochs

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-epochs artifact.
const ContractWasmSHA256 = "a3e09f9f7294a1d1eb1219480ec843b7c716ea217c767f6ded3d45011e31c630"

//go:embed x_epochs.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-epochs: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-epochs Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
