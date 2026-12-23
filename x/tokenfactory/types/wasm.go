package types

import (
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Local stand-in for the integrator's embed of x_tokenfactory.wasm.gz.
//
//go:embed x_tokenfactory.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-tokenfactory: decompress embedded Wasm: %v", err))
	}
	return code
})

func ContractWasm() []byte { return contractWasm() }
