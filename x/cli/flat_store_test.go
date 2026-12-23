package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestOpenFlatStore(t *testing.T) {
	open := func(t *testing.T, chainID string, imported bool) error {
		home := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(home, "config"), 0o755))
		genesis := &cmttypes.GenesisDoc{ChainID: chainID}
		require.NoError(t, genesis.ValidateAndComplete())
		require.NoError(t, genesis.SaveAs(filepath.Join(home, "config", "genesis.json")))
		if imported {
			db, err := pebble.Open(filepath.Join(home, "data", "flat.db"), &pebble.Options{})
			require.NoError(t, err)
			require.NoError(t, db.Close())
		}
		_, closeStore, err := openFlatStore(home, log.NewNopLogger())
		if err == nil {
			require.NoError(t, closeStore())
		}
		return err
	}

	require.NoError(t, open(t, "nibiru-localnet-0", true))
	require.ErrorIs(t, open(t, "nibiru-localnet-0", false), pebble.ErrDBDoesNotExist)
	for _, chainID := range []string{"cataclysm-1", "nibiru-testnet-2", "my-nibiru-localnet-0"} {
		require.ErrorContains(t, open(t, chainID, true), "is not a localnet")
	}
}
