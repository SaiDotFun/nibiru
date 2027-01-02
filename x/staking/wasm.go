package staking

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-staking artifact.
const ContractWasmSHA256 = "1a6f64ae9275bca8fdcb8470bf7d98e030c73ba9a9daac5465a6b67d47dd543f"

//go:embed x_staking.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-staking: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-staking Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
