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
const ContractWasmSHA256 = "6618d5225e33a2632df889dce0ebe4936f12fbbb24bbd5776679d2fbd6b2264e"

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
