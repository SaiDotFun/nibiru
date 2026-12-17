package sudo

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-sudo artifact.
const ContractWasmSHA256 = "1487cb9117829d66d479965c2e11e39221c0b4fd8ed6836e1c814103a6503238"

//go:embed x_sudo.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-sudo: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-sudo Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
