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
const ContractWasmSHA256 = "3ed9abccf98e6e8f199932f3a16559d817b72fc40b931f444d4e01fee5a12b48"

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
