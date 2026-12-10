package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcserver "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

func TestProxyRejectsStructuredSubscriptions(t *testing.T) {
	manager := rpcserver.NewWebsocketManager(RPCRoutes(nil))
	server := httptest.NewServer(http.HandlerFunc(manager.WebsocketHandler))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))

	for _, method := range []string{"subscribe", "unsubscribe"} {
		for _, tc := range []struct {
			params map[string]any
			want   string
		}{
			{map[string]any{"filter": map[string]bool{"blocks": true}}, "structured subscription filters"},
			{map[string]any{"query": "trade.id EXISTS", "slim": true}, "slim subscriptions"},
		} {
			req, err := rpctypes.MapToRequest(rpctypes.JSONRPCIntID(1), method, tc.params)
			require.NoError(t, err)
			require.NoError(t, conn.WriteJSON(req))
			var response rpctypes.RPCResponse
			require.NoError(t, conn.ReadJSON(&response))
			require.ErrorContains(t, response.Error, tc.want+" are not supported by the light proxy")
		}
	}
}
