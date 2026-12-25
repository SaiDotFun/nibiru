//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

func TestActivationReplayCallback(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	dir := filepath.Join(ctx.Config.RootDir, "data")
	open := func() (dbm.DB, error) { return dbm.NewDB("application", dbm.PebbleDBBackend, dir) }
	db, err := open()
	require.NoError(t, err)
	node, _ := testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	hashes := map[int64][]byte{}
	server := node.ABCIServer()
	for h := int64(1); h <= 3; h++ {
		now := time.Unix(1700000000+h, 0).UTC()
		header := tmproto.Header{Height: h, Time: now, AppHash: node.LastCommitID().Hash}
		if h == 3 {
			cache := node.CommitMultiStore().CacheMultiStore()
			require.NoError(t, node.UpgradeKeeper.ScheduleUpgrade(sdk.NewContext(cache, header, false, ctx.Logger), upgradetypes.Plan{Name: "e2e-x-upgrade-next", Height: 4}))
			cache.Write()
		}
		_, err = server.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: h, Time: now, Header: &header, Hash: make([]byte, 32)})
		require.NoError(t, err)
		_, err = server.Commit(t.Context(), &abci.RequestCommit{})
		require.NoError(t, err)
		hashes[h] = node.LastCommitID().Hash
	}
	// Simulate the predecessor committing U without the flat handler.
	hashes[4] = node.CommitMultiStore().Commit().Hash
	require.NoError(t, db.Close())
	const chain = "nibiru-localnet-0"
	choose := func() (bool, error) {
		return flatshadow.ChooseActivation(t.Context(), dir, chain, false, open, ctx.Logger, func(first int64, before, stale []byte) error {
			require.EqualValues(t, 4, first)
			require.Equal(t, hashes[3], before)
			require.Equal(t, hashes[4], stale)
			return checkFlatReplay(ctx.Config, chain, first, before, stale)
		})
	}
	writeConsensus(t, ctx, hashes, 4, 0)
	blocksPath := filepath.Join(dir, "blockstore.db")
	require.NoError(t, os.Rename(blocksPath, blocksPath+".saved"))
	flat, err := choose()
	require.ErrorContains(t, err, "missing blockstore")
	require.False(t, flat)
	require.NoError(t, os.Rename(blocksPath+".saved", blocksPath))
	flat, err = choose()
	require.NoError(t, err)
	require.True(t, flat)
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		require.EqualValues(t, 4, blocks.Height())
		require.EqualValues(t, 3, state.LastBlockHeight)
		require.Equal(t, hashes[3], state.AppHash)
	})
}
