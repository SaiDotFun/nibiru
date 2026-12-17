package node

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestCheckMainnetBuild(t *testing.T) {
	genesisFile := filepath.Join(t.TempDir(), "genesis.json")
	for _, arch := range []string{"amd64", "arm64"} {
		require.NoError(t, CheckMainnetBuild(genesisFile, MainnetPlatformError("linux", arch)))
	}
	unsupported := MainnetPlatformError("darwin", "arm64")
	require.ErrorContains(t, MainnetPlatformError("linux", "riscv64"), "platform linux/riscv64")
	require.ErrorContains(t, CheckMainnetBuild(genesisFile, unsupported), "cannot determine whether the node is on mainnet")

	localnet := &types.GenesisDoc{ChainID: "nibiru-localnet-0"}
	require.NoError(t, localnet.SaveAs(genesisFile))
	require.NoError(t, CheckMainnetBuild(genesisFile, unsupported))

	mainnet := &types.GenesisDoc{ChainID: types.NibiruMainnetChainID}
	require.NoError(t, mainnet.SaveAs(genesisFile))
	for range 2 {
		require.ErrorContains(t, CheckMainnetBuild(genesisFile, unsupported), "platform darwin/arm64")
	}
	require.NoError(t, CheckMainnetBuild(genesisFile, MainnetPlatformError("linux", "amd64")))
}
