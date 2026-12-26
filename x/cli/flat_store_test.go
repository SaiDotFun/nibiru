//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
)

func TestPublicFlatStart(t *testing.T) {
	const chain = "nibiru-testnet-2"
	home := t.TempDir()
	genesis := filepath.Join(home, "config", "genesis.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(genesis), 0700))
	require.NoError(t, (&cmttypes.GenesisDoc{ChainID: chain}).SaveAs(genesis))
	opts := viper.New()
	opts.Set(flags.FlagHome, home)
	opts.Set(flags.FlagChainID, chain)
	logger := log.NewNopLogger()
	dir := filepath.Join(home, "data")

	// Even with an open flat database, an unregistered public chain must refuse it.
	db, err := flatshadow.OpenStore(dir, true, logger)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	require.PanicsWithError(t, "--flat-store cannot be used on "+chain+": it is not a localnet", func() {
		newFlatApp(logger, db, nil, opts, nil)
	})

	// Change only the test fixture, and leave manual activation forbidden.
	u, err := upgrades.FlatUpgrade("nibiru-localnet-0")
	require.NoError(t, err)
	require.NotNil(t, u)
	original := u.FlatStore.ChainIDs
	defer func() { u.FlatStore.ChainIDs = original }()
	u.FlatStore.ChainIDs = []string{chain}
	require.ErrorContains(t, flatshadow.RequireLocalnet(flatshadow.StoreFlag, genesis), "not a localnet")
	app := newFlatApp(logger, db, nil, opts, nil)
	closeStore, err := flatshadow.CloseStore(app)
	require.NoError(t, err)
	require.NoError(t, app.Close())
	require.NoError(t, closeStore())
}
