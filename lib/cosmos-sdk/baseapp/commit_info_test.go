package baseapp_test

import (
	"testing"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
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
