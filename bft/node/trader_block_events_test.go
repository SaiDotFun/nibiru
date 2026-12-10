package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	settlementTestTx       = "settlement=committed"
	settlementBothTx       = "settlement=both"
	settlementBobTx        = "settlement=bob"
	settlementTestBob      = "nibi1bob"
	settlementTestReqType  = "wasm-sai/perp/market_order_requested"
	settlementTestTrader   = "nibi1alice"
	settlementTestFillType = "wasm-sai/perp/market_order_filled"
	settlementTestVoidType = "wasm-sai/perp/market_order_cancelled"
)

type settlementTestApp struct {
	abci.Application
}

func (app settlementTestApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	res, err := app.Application.FinalizeBlock(ctx, req)
	if err != nil {
		return nil, err
	}
	for i, tx := range req.Txs {
		var traders []string
		switch string(tx) {
		case settlementTestTx:
			traders = []string{settlementTestTrader}
		case settlementBothTx:
			traders = []string{settlementTestTrader, settlementTestBob}
		case settlementBobTx:
			traders = []string{settlementTestBob}
		}
		for _, trader := range traders {
			attr := abci.EventAttribute{Key: "trader", Value: trader, Index: true}
			res.TxResults[i].Events = append(res.TxResults[i].Events, abci.Event{
				Type: settlementTestReqType, Attributes: []abci.EventAttribute{attr},
			})
			for _, eventType := range []string{settlementTestFillType, settlementTestVoidType} {
				attrs := []abci.EventAttribute{attr}
				if trader == settlementTestBob && eventType == settlementTestFillType {
					attrs = append(attrs, abci.EventAttribute{Key: "status", Value: "filled", Index: true})
				}
				res.Events = append(res.Events, abci.Event{
					Type: eventType, Attributes: append(attrs, abci.EventAttribute{Key: "mode", Value: "EndBlock"}),
				})
			}
		}
	}
	return res, nil
}

func TestNewBlockEventsWebSocketFiltersWasmSettlementsByTrader(t *testing.T) {
	config := test.ResetTestRoot("block_events_trader")
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
	config.RPC.ListenAddress = "tcp://127.0.0.1:0"
	config.RPC.GRPCListenAddress = ""
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	config.P2P.PexReactor = false

	node := startSettlementTestNode(t, config)

	addr := url.URL{Scheme: "ws", Host: node.rpcListeners[0].Addr().String(), Path: "/websocket"}
	socket, _, err := websocket.DefaultDialer.Dial(addr.String(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, socket.Close()) })
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(10*time.Second)))

	seen := make(map[string]string)
	for i, filter := range []struct{ eventType, trader string }{
		{settlementTestFillType, settlementTestTrader},
		{settlementTestVoidType, settlementTestTrader},
		{settlementTestFillType, settlementTestBob},
	} {
		query := fmt.Sprintf("tm.event='NewBlockEvents' AND %s.trader='%s'", filter.eventType, filter.trader)
		require.NoError(t, socket.WriteJSON(map[string]any{
			"jsonrpc": "2.0", "id": i + 1, "method": "subscribe", "params": map[string]string{"query": query},
		}))
		var ack rpctypes.RPCResponse
		require.NoError(t, socket.ReadJSON(&ack))
		require.Nil(t, ack.Error)
		if filter.trader == settlementTestTrader {
			seen[query] = filter.eventType
		}
	}

	env, err := node.ConfigureRPC()
	require.NoError(t, err)
	committed, err := env.BroadcastTxCommit(&rpctypes.Context{}, types.Tx(settlementTestTx))
	require.NoError(t, err)
	require.Zero(t, committed.CheckTx.Code)
	require.Zero(t, committed.TxResult.Code)

	for len(seen) > 0 {
		var frame rpctypes.RPCResponse
		require.NoError(t, socket.ReadJSON(&frame))
		require.Nil(t, frame.Error)
		var event coretypes.ResultEvent
		require.NoError(t, cmtjson.Unmarshal(frame.Result, &event))
		wantType, matched := seen[event.Query]
		require.True(t, matched, "unexpected settlement query %q", event.Query)
		delete(seen, event.Query)
		block, ok := event.Data.(types.EventDataNewBlockEvents)
		require.True(t, ok)
		require.Equal(t, committed.Height, block.Height)
		require.Contains(t, block.Events, abci.Event{
			Type: wantType,
			Attributes: []abci.EventAttribute{
				{Key: "trader", Value: settlementTestTrader, Index: true},
				{Key: "mode", Value: "EndBlock"},
			},
		})
	}

	require.NoError(t, socket.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	var unexpected json.RawMessage
	err = socket.ReadJSON(&unexpected)
	var timeout net.Error
	require.ErrorAs(t, err, &timeout, "unexpected event for a different trader: %s", unexpected)
	require.True(t, timeout.Timeout())
}

func startSettlementTestNode(t *testing.T, config *cfg.Config) *Node {
	t.Helper()
	key, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)
	node, err := NewNodeWithContext(t.Context(), config,
		privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()),
		key,
		proxy.NewLocalClientCreator(settlementTestApp{kvstore.NewInMemoryApplication()}),
		DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider,
		DefaultMetricsProvider(config.Instrumentation), log.NewNopLogger(),
	)
	require.NoError(t, err)
	require.NoError(t, node.Start())
	t.Cleanup(func() { require.NoError(t, node.Stop()) })

	return node
}
