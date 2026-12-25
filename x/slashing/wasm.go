package slashing

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractWasmSHA256 is the checksum of the optimized x-slashing artifact.
const ContractWasmSHA256 = "8ab93c0cc380d7e154bb27a347a89533b864acf64c728bc79de3090bfaddeb84"

//go:embed x_slashing.wasm.gz
var contractWasmGz []byte

var contractWasm = sync.OnceValue(func() []byte {
	code, err := ioutils.Uncompress(contractWasmGz, int64(wasmtypes.MaxWasmSize))
	if err != nil {
		panic(fmt.Sprintf("x-slashing: decompress embedded Wasm: %v", err))
	}
	return code
})

// ContractWasm returns a copy of the optimized x-slashing Wasm bytecode.
func ContractWasm() []byte {
	return bytes.Clone(contractWasm())
}
