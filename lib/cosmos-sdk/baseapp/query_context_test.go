package baseapp_test

import (
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// Run with -race: queries read the check state while blocks replace it.
func TestCreateQueryContextDuringBlocks(t *testing.T) {
	// Queries read their own store, so that only the check state is shared.
	queryStore := store.NewCommitMultiStore(dbm.NewMemDB())
	require.NoError(t, queryStore.LoadLatestVersion())
	queryStore.Commit()

	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), dbm.NewMemDB(),
		func([]byte) (sdk.Tx, error) { return nil, nil })
	app.SetParamStore(&paramStore{db: dbm.NewMemDB()})
	app.SetQueryMultiStore(queryStore)
	require.NoError(t, app.LoadLatestVersion())

	ctx := t.Context()
	transport := app.ABCIServer()
	_, err := transport.InitChain(ctx, &abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})
	require.NoError(t, err)
	runBlock := func(height int64) {
		_, err := transport.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: height, Time: time.Unix(100+height, 0)})
		require.NoError(t, err)
		_, err = transport.Commit(ctx, &abci.RequestCommit{})
		require.NoError(t, err)
	}
	runBlock(1)

	const lastHeight = 50
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		last := time.Unix(101, 0)
		for {
			queryCtx, err := app.CreateQueryContext(0, false)
			if err != nil {
				t.Error(err)
				return
			}
			blockTime := queryCtx.BlockTime()
			if blockTime.Before(last) || blockTime.After(time.Unix(100+lastHeight, 0)) {
				t.Errorf("block time %s after %s", blockTime, last)
				return
			}
			last = blockTime
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	for height := int64(2); height <= lastHeight; height++ {
		runBlock(height)
	}
	close(stop)
	<-stopped
}
