package baseapp_test

import (
	"context"
	"errors"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

type failingListener struct {
	recordingListener
	err error
}

func (l *failingListener) ListenBeginBlock(context.Context, sdk.RequestBeginBlock, sdk.ResponseBeginBlock) error {
	return l.err
}

func TestFinalizeBlockReturnsOnlyRestartErrors(t *testing.T) {
	listener := &failingListener{}
	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), dbm.NewMemDB(), nil)
	app.SetParamStore(&paramStore{db: dbm.NewMemDB()})
	app.SetStreamingService(listener)
	app.InitChain(abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})
	finalize := func(height int64) error {
		_, err := app.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: height, Time: time.Unix(100+height, 0).UTC()})
		return err
	}
	require.NoError(t, finalize(1))
	app.Commit()

	want := baseapp.RestartError{Height: 2, Reason: "planted"}
	listener.err = want
	for range 2 { // a refused block leaves nothing behind
		var got baseapp.RestartError
		require.ErrorAs(t, finalize(2), &got)
		require.Equal(t, want, got)
		require.EqualValues(t, 1, app.LastBlockHeight())
	}

	listener.err = nil
	require.NoError(t, finalize(2))
	app.Commit()
	require.EqualValues(t, 2, app.LastBlockHeight())

	listener.err = errors.New("another failure")
	require.PanicsWithError(t, "BeginBlock listening hook failed, height: 3, err: another failure", func() {
		_ = finalize(3)
	})
}
