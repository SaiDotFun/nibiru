package multi

import (
	"context"
	"encoding/binary"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// TestBaseApp runs genesis, blocks, queries and a restart between
// FinalizeBlock and Commit through the ABCI server that consensus calls.
func TestBaseApp(t *testing.T) {
	db := newDB(t)
	key := types.NewKVStoreKey("counter")
	count := func(ctx sdk.Context) uint64 {
		return binary.BigEndian.Uint64(ctx.KVStore(key).Get([]byte("n")))
	}
	open := func(db *pebble.DB) (*baseapp.BaseApp, abci.Application) {
		store := NewStore(db, log.NewNopLogger())
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		app := baseapp.NewBaseApp("counter", log.NewNopLogger(), dbm.NewMemDB(), nil,
			func(app *baseapp.BaseApp) { app.SetCMS(store) })
		app.MountKVStores(map[string]*types.KVStoreKey{"counter": key})
		app.SetInitChainer(func(ctx sdk.Context, _ abci.RequestInitChain) abci.ResponseInitChain {
			ctx.KVStore(key).Set([]byte("n"), binary.BigEndian.AppendUint64(nil, 100))
			return abci.ResponseInitChain{}
		})
		app.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
			ctx.KVStore(key).Set([]byte("n"), binary.BigEndian.AppendUint64(nil, count(ctx)+1))
			return sdk.ResponseBeginBlock{}
		})
		require.NoError(t, app.LoadLatestVersion())
		return app, app.ABCIServer()
	}
	ctx := context.Background()
	finalize := func(server abci.Application, height int64) []byte {
		res, err := server.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: height, Time: blockTime(height)})
		require.NoError(t, err)
		return res.AppHash
	}

	app, server := open(db)
	_, err := server.InitChain(ctx, &abci.RequestInitChain{InitialHeight: 1, Time: blockTime(0)})
	require.NoError(t, err)
	for height := int64(1); height <= 5; height++ {
		hash := finalize(server, height)
		_, err = server.Commit(ctx, &abci.RequestCommit{})
		require.NoError(t, err)
		require.Equal(t, hash, app.LastCommitID().Hash)
	}

	finalized := finalize(server, 6) // the process stops before Commit
	app, server = open(db)
	info, err := server.Info(ctx, &abci.RequestInfo{})
	require.NoError(t, err)
	require.Equal(t, int64(5), info.LastBlockHeight)
	require.Equal(t, finalized, finalize(server, 6), "replaying the block gives the same hash")
	_, err = server.Commit(ctx, &abci.RequestCommit{})
	require.NoError(t, err)

	for height := int64(1); height <= 6; height++ {
		query, err := app.CreateQueryContext(height, false)
		require.NoError(t, err)
		require.Equal(t, uint64(100+height), count(query))
		info, err := app.CommitMultiStore().GetCommitInfo(height)
		require.NoError(t, err)
		require.Equal(t, blockTime(height), info.Timestamp)
	}
	res, err := server.Query(ctx, &abci.RequestQuery{Path: "/store/counter/key", Data: []byte("n"), Height: 3})
	require.NoError(t, err)
	require.Equal(t, uint64(103), binary.BigEndian.Uint64(res.Value))
}
