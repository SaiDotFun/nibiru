package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestFlatStoreRequiresLocalnet(t *testing.T) {
	require.Error(t, requireLocalnet(t.TempDir()), "a home without a genesis file")
	for chainID, ok := range map[string]bool{
		"nibiru-localnet-0":    true,
		"cataclysm-1":          false,
		"nibiru-testnet-2":     false,
		"my-nibiru-localnet-0": false,
	} {
		home := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(home, "config"), 0o755))
		genesis := &cmttypes.GenesisDoc{ChainID: chainID}
		require.NoError(t, genesis.ValidateAndComplete())
		require.NoError(t, genesis.SaveAs(filepath.Join(home, "config", "genesis.json")))
		if ok {
			require.NoError(t, requireLocalnet(home), chainID)
		} else {
			require.ErrorContains(t, requireLocalnet(home), "is not a localnet", chainID)
		}
	}
}
