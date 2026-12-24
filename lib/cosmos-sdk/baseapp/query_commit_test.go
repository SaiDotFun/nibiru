package baseapp_test

import (
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// A latest query must see a header and store version from the same commit.
func TestQueryContextDuringCommit(t *testing.T) {
	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), dbm.NewMemDB(), nil)
	key := storetypes.NewKVStoreKey("counter")
	app.MountStores(key)
	app.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
		ctx.KVStore(key).Set([]byte("height"), []byte{byte(ctx.BlockHeight())})
		if ctx.BlockHeight()%2 == 0 {
			ctx.KVStore(key).Set([]byte("toggle"), []byte("on"))
		} else {
			ctx.KVStore(key).Delete([]byte("toggle"))
		}
		return sdk.ResponseBeginBlock{}
	})
	require.NoError(t, app.LoadLatestVersion())
	commit := func(h int64) {
		header := tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC()}
		app.BeginBlock(sdk.RequestBeginBlock{Header: header})
		app.Commit()
	}
	commit(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for h := int64(2); h <= 100; h++ {
			commit(h)
		}
	}()
	defer func() { <-done }()
	for i := 0; i < 200; i++ {
		ctx, err := app.CreateQueryContext(0, false)
		require.NoError(t, err)
		require.Equal(t, ctx.BlockHeight(), ctx.BlockTime().Unix())
		require.Equal(t, []byte{byte(ctx.BlockHeight())}, ctx.KVStore(key).Get([]byte("height")))
		require.Nil(t, ctx.KVStore(key).Get([]byte("absent")))
		require.Equal(t, ctx.BlockHeight()%2 == 0, ctx.KVStore(key).Get([]byte("toggle")) != nil)
		it := ctx.KVStore(key).Iterator(nil, nil)
		require.True(t, it.Valid())
		require.Equal(t, []byte{byte(ctx.BlockHeight())}, it.Value())
		it.Next()
		require.Equal(t, ctx.BlockHeight()%2 == 0, it.Valid())
		require.NoError(t, it.Close())
		raw := app.Query(abci.RequestQuery{Path: "/store/counter/key", Data: []byte("height")})
		require.Zero(t, raw.Code, raw.Log)
		require.Equal(t, []byte{byte(raw.Height)}, raw.Value)
	}
}
