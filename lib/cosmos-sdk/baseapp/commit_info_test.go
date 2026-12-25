package baseapp_test

import (
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// otherStore is a CommitMultiStore whose concrete type is not rootmulti.Store.
type otherStore struct{ sdk.CommitMultiStore }

// Block time at a past height must not depend on the store's concrete type.
func TestHistoricalBlockTimeWithOtherStore(t *testing.T) {
	db := dbm.NewMemDB()
	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), db, nil)
	app.SetCMS(otherStore{store.NewCommitMultiStore(db)})
	app.MountStores(sdk.NewKVStoreKey("main"))
	require.NoError(t, app.LoadLatestVersion())

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	timeAt := func(height int64) time.Time {
		return start.Add(time.Duration(height) * time.Minute)
	}
	for height := int64(1); height <= 3; height++ {
		header := tmproto.Header{Height: height, Time: timeAt(height)}
		app.BeginBlock(sdk.RequestBeginBlock{Header: header})
		app.Commit()
	}

	for height := int64(1); height <= 3; height++ {
		info, err := app.CommitMultiStore().GetCommitInfo(height)
		require.NoError(t, err)
		require.True(t, timeAt(height).Equal(info.Timestamp))

		ctx, err := app.CreateQueryContext(height, false)
		require.NoError(t, err)
		require.Equal(t, timeAt(height), ctx.BlockTime().UTC())
	}
}

// A restarted node must know the time of its last block before it gets a new one.
// Wasm queries panic without a block time.
func TestLastBlockTimeAfterRestart(t *testing.T) {
	db := dbm.NewMemDB()
	key := sdk.NewKVStoreKey("main")
	start := func() *baseapp.BaseApp {
		app := baseapp.NewBaseApp(t.Name(), defaultLogger(), db, nil)
		app.MountStores(key)
		require.NoError(t, app.LoadLatestVersion())
		return app
	}

	app := start()
	blockTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	app.BeginBlock(sdk.RequestBeginBlock{Header: tmproto.Header{Height: 1, Time: blockTime}})
	app.Commit()

	app = start()
	for _, height := range []int64{0, 1} { // 0 is the last height.
		ctx, err := app.CreateQueryContext(height, false)
		require.NoError(t, err)
		require.Equal(t, int64(1), ctx.BlockHeight())
		require.Equal(t, blockTime, ctx.BlockTime().UTC())
	}

	next := blockTime.Add(time.Minute)
	app.BeginBlock(sdk.RequestBeginBlock{Header: tmproto.Header{Height: 2, Time: next}})
	app.Commit()
	ctx, err := app.CreateQueryContext(0, false)
	require.NoError(t, err)
	require.Equal(t, next, ctx.BlockTime().UTC())
}
