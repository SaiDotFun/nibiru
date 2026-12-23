package baseapp_test

import (
	"context"
	"sync"
	"testing"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

// recordingListener records each ABCI listener call and the response it got.
type recordingListener struct {
	calls      []string
	beginRes   sdk.ResponseBeginBlock
	deliverRes abci.ExecTxResult
	endRes     sdk.ResponseEndBlock
}

func (l *recordingListener) ListenBeginBlock(_ context.Context, _ sdk.RequestBeginBlock, res sdk.ResponseBeginBlock) error {
	l.calls = append(l.calls, "begin")
	l.beginRes = res
	return nil
}

func (l *recordingListener) ListenDeliverTx(_ context.Context, _ sdk.RequestDeliverTx, res abci.ExecTxResult) error {
	l.calls = append(l.calls, "deliver")
	l.deliverRes = res
	return nil
}

func (l *recordingListener) ListenEndBlock(_ context.Context, _ sdk.RequestEndBlock, res sdk.ResponseEndBlock) error {
	l.calls = append(l.calls, "end")
	l.endRes = res
	return nil
}

func (l *recordingListener) ListenCommit(context.Context, sdk.ResponseCommit) error {
	l.calls = append(l.calls, "commit")
	return nil
}

func (*recordingListener) Stream(*sync.WaitGroup) error { return nil }

func (*recordingListener) Listeners() map[storetypes.StoreKey][]storetypes.WriteListener {
	return nil
}

func (*recordingListener) Close() error { return nil }

// FinalizeBlock must stream each phase, then Commit, in order. Failed
// transactions still produce an execution result and a listener notification.
func TestABCI_ListenersSeeEachResponseOnce(t *testing.T) {
	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), dbm.NewMemDB(),
		func([]byte) (sdk.Tx, error) { return nil, sdkerrors.ErrTxDecode.Wrap("undecodable") })
	pool := new(keyedRemovalMempool)
	app.SetMempool(pool)
	app.SetParamStore(&paramStore{db: dbm.NewMemDB()})
	listener := &recordingListener{}
	app.SetStreamingService(listener)
	heightTime := time.Unix(100, 0).UTC()
	app.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
		require.Equal(t, []byte{9}, ctx.BlockHeader().LastCommitHash)
		return sdk.ResponseBeginBlock{Events: []abci.Event{{Type: "begin"}}}
	})
	waitSet := false
	app.SetCommitWaitSource(func() (time.Duration, bool) { return 0, waitSet }, nil)
	app.SetEndBlocker(func(sdk.Context, sdk.RequestEndBlock) sdk.ResponseEndBlock {
		waitSet = true
		return sdk.ResponseEndBlock{
			ValidatorUpdates: []abci.ValidatorUpdate{{Power: 7}},
			Events:           []abci.Event{{Type: "end"}},
		}
	})

	transport := app.ABCIServer()
	_, err := transport.InitChain(t.Context(), &abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})
	require.NoError(t, err)
	res, err := transport.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{
		Height: 1, Time: heightTime, Txs: [][]byte{[]byte("not a tx")},
		Header: &tmproto.Header{Height: 1, Time: heightTime, LastCommitHash: []byte{9}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"begin", "deliver", "end"}, listener.calls)
	require.Len(t, res.TxResults, 1)
	require.False(t, res.TxResults[0].IsOK())
	require.Equal(t, listener.deliverRes, *res.TxResults[0])
	require.Equal(t, listener.endRes.ValidatorUpdates, res.ValidatorUpdates)
	require.Equal(t, []abci.Event{
		{Type: "begin", Attributes: []abci.EventAttribute{{Key: "mode", Value: "BeginBlock"}}},
		{Type: "end", Attributes: []abci.EventAttribute{{Key: "mode", Value: "EndBlock"}}},
	}, res.Events)
	require.Empty(t, listener.beginRes.Events[0].Attributes)
	require.Empty(t, listener.endRes.Events[0].Attributes)
	require.Equal(t, &abci.CommitWait{}, res.NextBlockCommitWait)
	info, err := transport.Info(t.Context(), &abci.RequestInfo{})
	require.NoError(t, err)
	require.Nil(t, info.NextBlockCommitWait)

	check := &abci.RequestCheckTx{Tx: []byte("not a tx")}
	checkRes, err := transport.CheckTx(t.Context(), check)
	require.NoError(t, err)
	require.Equal(t, sdkerrors.ErrBlockCommitPending.ABCICode(), checkRes.Code)
	checkRes, err = transport.CheckTx(t.Context(), &abci.RequestCheckTx{
		Tx: check.Tx, Type: abci.CheckTxType_Recheck,
	})
	require.NoError(t, err)
	require.Equal(t, sdkerrors.ErrBlockCommitPending.ABCICode(), checkRes.Code)
	require.Len(t, pool.removed, 1, "only DeliverTx should remove a transaction while the block is uncommitted")
	_, _, err = app.Simulate(check.Tx)
	require.ErrorIs(t, err, sdkerrors.ErrBlockCommitPending)

	_, err = transport.Commit(t.Context(), &abci.RequestCommit{})
	require.NoError(t, err)
	require.Equal(t, []string{"begin", "deliver", "end", "commit"}, listener.calls)
	info, err = transport.Info(t.Context(), &abci.RequestInfo{})
	require.NoError(t, err)
	require.EqualValues(t, 1, info.LastBlockHeight)
	require.Equal(t, res.AppHash, info.LastBlockAppHash)
	require.Equal(t, &abci.CommitWait{}, info.NextBlockCommitWait)

	checkRes, err = transport.CheckTx(t.Context(), check)
	require.NoError(t, err)
	require.Equal(t, sdkerrors.ErrTxDecode.ABCICode(), checkRes.Code)
	_, _, err = app.Simulate(check.Tx)
	require.ErrorIs(t, err, sdkerrors.ErrTxDecode)
}
