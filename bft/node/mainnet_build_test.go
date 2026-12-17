package node

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestCheckMainnetBuild(t *testing.T) {
	mainnetFile := filepath.Join(t.TempDir(), "genesis.json")
	require.NoError(t, (&types.GenesisDoc{ChainID: types.NibiruMainnetChainID}).SaveAs(mainnetFile))
	localnetFile := filepath.Join(t.TempDir(), "genesis.json")
	require.NoError(t, (&types.GenesisDoc{ChainID: "nibiru-localnet-0"}).SaveAs(localnetFile))
	missingFile := filepath.Join(t.TempDir(), "genesis.json")

	for _, arch := range []string{"amd64", "arm64"} {
		require.NoError(t, CheckMainnetBuild(missingFile, "", MainnetPlatformError("linux", arch)))
	}
	unsupported := MainnetPlatformError("darwin", "arm64")
	require.ErrorContains(t, MainnetPlatformError("linux", "riscv64"), "platform linux/riscv64")
	require.NoError(t, CheckMainnetBuild(localnetFile, "", unsupported))
	require.ErrorContains(t, CheckMainnetBuild(mainnetFile, "", unsupported), "platform darwin/arm64")
	require.ErrorContains(t, CheckMainnetBuild(mainnetFile, "other-chain", unsupported), "cannot start on mainnet")
	require.ErrorContains(t, CheckMainnetBuild(localnetFile, types.NibiruMainnetChainID, unsupported), "cannot start on mainnet")
	require.ErrorContains(t, CheckMainnetBuild(missingFile, "", unsupported), "cannot determine whether the node is on mainnet")

	// Repeating a rejected preflight leaves the same genesis usable.
	require.ErrorContains(t, CheckMainnetBuild(mainnetFile, "", unsupported), "platform darwin/arm64")
	require.NoError(t, CheckMainnetBuild(mainnetFile, "", MainnetPlatformError("linux", "amd64")))
}
