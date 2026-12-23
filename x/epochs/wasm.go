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
const ContractWasmSHA256 = "4c974915558d13e76f9504de7636cd7b9f6b941884c3086c31a2a827750c70f8"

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
