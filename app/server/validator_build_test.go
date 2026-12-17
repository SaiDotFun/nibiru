package server

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

func TestWasmCompilerError(t *testing.T) {
	for _, tc := range []struct {
		name, expected, compiler, wantErr string
		metadataErr                       error
	}{
		{name: "singlepass", expected: mainnetWasmCompiler, compiler: "singlepass"},
		{name: "legacy singlepass", expected: mainnetWasmCompiler, metadataErr: wasmvm.ErrMissingBuildMetadata},
		{name: "wrong compiler", expected: mainnetWasmCompiler, compiler: "cranelift", wantErr: "found \"cranelift\""},
		{name: "legacy after compiler switch", expected: "cranelift", metadataErr: wasmvm.ErrMissingBuildMetadata, wantErr: "found \"singlepass\""},
		{name: "malformed metadata", expected: mainnetWasmCompiler, metadataErr: errors.New("invalid libwasmvm build metadata"), wantErr: "invalid libwasmvm build metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := wasmCompilerError(tc.expected, wasmvm.BuildInfo{Compiler: tc.compiler}, tc.metadataErr)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}
