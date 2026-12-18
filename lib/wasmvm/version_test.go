package wasmvm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseBuildInfo(t *testing.T) {
	info, err := parseBuildInfo("1.5.10-nibiru.1+nibiru-wasmvm.cranelift.7.4.2.7838365f36342d756e6b6e6f776e2d6c696e75782d676e75")
	require.NoError(t, err)
	require.Equal(t, BuildInfo{
		Version: "1.5.10-nibiru.1", Compiler: "cranelift",
		CompilerVersion: "7.4.2", Target: "x86_64-unknown-linux-gnu",
	}, info)

	info, err = parseBuildInfo("1.5.10-nibiru.1")
	require.ErrorContains(t, err, "lacks compiler and target metadata")
	require.Equal(t, BuildInfo{Version: "1.5.10-nibiru.1"}, info)

	_, err = parseBuildInfo("1.5.10-nibiru.1+nibiru-wasmvm.cranelift")
	require.ErrorContains(t, err, "invalid libwasmvm build metadata")
	_, err = parseBuildInfo("1.5.10-nibiru.1+nibiru-wasmvm.cranelift.7.4.2.x86_64-unknown-linux-gnu")
	require.ErrorContains(t, err, "invalid libwasmvm target metadata")
}
