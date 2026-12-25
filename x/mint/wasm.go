package mint

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-mint artifact.
const ContractWasmSHA256 = "c7d50d29e796d6be9fd8137ca35345e2c0a79a03ac86c266d2c2c78bc6dfa4e1"

//go:embed x_mint.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-mint: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-mint Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
