package distribution

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-distribution artifact.
const ContractWasmSHA256 = "9e4f78124fbff8cf67787cbe2cd63c8b357f324259eaf1174ebe61094f9d37d0"

//go:embed x_distribution.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-distribution: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-distribution Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
