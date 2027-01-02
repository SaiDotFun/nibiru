package evm_test

import (
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
)

// Every tracer that evm.tracer can name works for a message that creates a
// contract, which has no To address, and for a call.
func TestNewTracerWithAndWithoutTo(t *testing.T) {
	for _, name := range []string{
		"", evm.TracerAccessList, evm.TracerJSON, evm.TracerMarkdown, evm.TracerStruct,
	} {
		for _, to := range []*gethcommon.Address{nil, {1}} {
			hooks := evm.NewTracer(name, core.Message{To: to}, nil, 1)
			require.NotNil(t, hooks, "%q to %v", name, to)
			if name == evm.TracerAccessList {
				require.NotNil(t, hooks.OnOpcode, "%q to %v", name, to)
			}
		}
	}
}
