package baseapp_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// recordingListener records each ABCI listener call and the response it got.
type recordingListener struct {
	calls      []string
	beginRes   abci.ResponseBeginBlock
	deliverRes abci.ResponseDeliverTx
	endRes     abci.ResponseEndBlock
}

func (l *recordingListener) ListenBeginBlock(_ context.Context, _ abci.RequestBeginBlock, res abci.ResponseBeginBlock) error {
	l.calls = append(l.calls, "begin")
	l.beginRes = res
	return nil
}

func (l *recordingListener) ListenDeliverTx(_ context.Context, _ abci.RequestDeliverTx, res abci.ResponseDeliverTx) error {
	l.calls = append(l.calls, "deliver")
	l.deliverRes = res
	return nil
}

func (l *recordingListener) ListenEndBlock(_ context.Context, _ abci.RequestEndBlock, res abci.ResponseEndBlock) error {
	l.calls = append(l.calls, "end")
	l.endRes = res
	return nil
}

func (l *recordingListener) ListenCommit(context.Context, abci.ResponseCommit) error {
	l.calls = append(l.calls, "commit")
	return nil
}

func (*recordingListener) Stream(*sync.WaitGroup) error { return nil }

func (*recordingListener) Listeners() map[storetypes.StoreKey][]storetypes.WriteListener {
	return nil
}

func (*recordingListener) Close() error { return nil }

// Each ABCI method calls the streaming listeners once, after the method's
// work, with the response it returns, including a failed DeliverTx. A later
// FinalizeBlock runs the same cores and must keep this.
func TestABCI_ListenersSeeEachResponseOnce(t *testing.T) {
	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), dbm.NewMemDB(),
		func([]byte) (sdk.Tx, error) { return nil, errors.New("undecodable") })
	app.SetParamStore(&paramStore{db: dbm.NewMemDB()})
	listener := &recordingListener{}
	app.SetStreamingService(listener)
	app.SetEndBlocker(func(sdk.Context, abci.RequestEndBlock) abci.ResponseEndBlock {
		return abci.ResponseEndBlock{ValidatorUpdates: []abci.ValidatorUpdate{{Power: 7}}}
	})
	app.InitChain(abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})

	begin := app.BeginBlock(abci.RequestBeginBlock{Header: tmproto.Header{Height: 1}})
	deliver := app.DeliverTx(abci.RequestDeliverTx{Tx: []byte("not a tx")})
	end := app.EndBlock(abci.RequestEndBlock{Height: 1})
	app.Commit()

	require.Equal(t, []string{"begin", "deliver", "end", "commit"}, listener.calls)
	require.Equal(t, begin, listener.beginRes)
	require.False(t, deliver.IsOK())
	require.Equal(t, deliver, listener.deliverRes)
	require.Equal(t, end, listener.endRes)
}
