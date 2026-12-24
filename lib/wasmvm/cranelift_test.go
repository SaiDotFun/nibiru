//go:build wasmvm_cranelift

package wasmvm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCraneliftBuildInfo(t *testing.T) {
	info, err := LibwasmvmBuildInfo()
	require.NoError(t, err)
	require.Equal(t, "cranelift", info.Compiler)
}
