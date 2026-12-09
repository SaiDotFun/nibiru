package node

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestNewBlockHeaderSlimWebSocket(t *testing.T) {
	config := test.ResetTestRoot("block_header_slim")
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
	config.RPC.ListenAddress = "tcp://127.0.0.1:0"
	config.RPC.GRPCListenAddress = ""
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	config.P2P.PexReactor = false

	node, err := DefaultNewNode(config, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, node.Start())
	t.Cleanup(func() { require.NoError(t, node.Stop()) })

	address := url.URL{Scheme: "ws", Host: node.rpcListeners[0].Addr().String(), Path: "/websocket"}
	socket, _, err := websocket.DefaultDialer.Dial(address.String(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, socket.Close()) })
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(10*time.Second)))

	query := types.EventQueryNewBlockHeaderSlim.String()
	require.NoError(t, socket.WriteJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "subscribe",
		"params":  map[string]string{"query": query},
	}))

	var lastHeight int64
	for received := 0; received < 2; {
		var frame struct {
			Error  json.RawMessage `json:"error"`
			Result struct {
				Query  string              `json:"query"`
				Events map[string][]string `json:"events"`
				Data   struct {
					Type  string          `json:"type"`
					Value json.RawMessage `json:"value"`
				} `json:"data"`
			} `json:"result"`
		}
		require.NoError(t, socket.ReadJSON(&frame))
		require.Empty(t, frame.Error)
		if frame.Result.Query == "" {
			continue // Subscription acknowledgment.
		}

		require.Equal(t, query, frame.Result.Query)
		require.Equal(t, "tendermint/event/NewBlockHeaderSlim", frame.Result.Data.Type)
		require.Equal(t, map[string][]string{types.EventTypeKey: {types.EventNewBlockHeaderSlim}}, frame.Result.Events)

		var data types.EventDataNewBlockHeaderSlim
		require.NoError(t, json.Unmarshal(frame.Result.Data.Value, &data))
		require.Positive(t, data.Height)
		if received > 0 {
			require.Equal(t, lastHeight+1, data.Height)
		}
		lastHeight = data.Height

		block := node.BlockStore().LoadBlock(data.Height)
		require.NotNil(t, block)
		require.JSONEq(t, fmt.Sprintf(`{"height":"%d","time":"%s"}`, block.Height, block.Time.UTC().Format(time.RFC3339Nano)), string(frame.Result.Data.Value))
		received++
	}
}
