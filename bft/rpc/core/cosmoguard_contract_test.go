package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcserver "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

// The public RPC proxy in lib/cosmoguard is a separate Go module, so it
// cannot import this package. Both sides read one fixture instead: this
// test checks the route arguments and canonical subscription identity.
func TestCosmoguardSubscribeContract(t *testing.T) {
	const fixture = "../../../lib/cosmoguard/pkg/cosmoguard/testdata/nibiru_subscribe_params.json"
	raw, err := os.ReadFile(fixture)
	require.NoError(t, err)
	type params struct {
		Query  *string          `json:"query"`
		Filter *json.RawMessage `json:"filter"`
		Slim   bool             `json:"slim"`
	}
	var contract struct {
		ArgNames   []string   `json:"arg_names"`
		Cases      []params   `json:"cases"`
		Equivalent [][]params `json:"equivalent"`
		Positional []struct {
			Client json.RawMessage `json:"client"`
			Node   json.RawMessage `json:"node"`
		} `json:"positional"`
		ProxyKeyDifferences map[string][]json.RawMessage `json:"proxy_key_differences"`
	}
	require.NoError(t, json.Unmarshal(raw, &contract))
	require.NotEmpty(t, contract.Cases)

	// A new subscribe argument must be added to the fixture, which makes
	// the proxy's test run against it.
	routes := (&Environment{}).GetRoutes()
	for _, method := range []string{"subscribe", "unsubscribe"} {
		require.Equal(t, strings.Join(contract.ArgNames, ","), routes[method].ArgNames(), method)
	}

	checkKey := func(c params) string {
		t.Helper()
		var filter json.RawMessage
		if c.Filter != nil {
			filter = *c.Filter
		}
		subscribe, err := subscriptionQuery(c.Query, filter, c.Slim, false)
		require.NoError(t, err, "%+v", c)
		unsubscribe, err := subscriptionQuery(c.Query, filter, c.Slim, true)
		require.NoError(t, err, "%+v", c)
		require.Equal(t, subscribe.String(), unsubscribe.String())
		return subscribe.String()
	}
	keys := map[string]bool{}
	for _, c := range contract.Cases {
		key := checkKey(c)
		require.False(t, keys[key], "distinct cases share key %q", key)
		keys[key] = true
	}
	for _, group := range contract.Equivalent {
		require.GreaterOrEqual(t, len(group), 2)
		want := checkKey(group[0])
		for _, c := range group[1:] {
			require.Equal(t, want, checkKey(c))
		}
	}
	t.Run("WebSocket params", func(t *testing.T) {
		env, _ := newSlimTestRPC(t)
		manager := rpcserver.NewWebsocketManager(env.GetRoutes())
		server := httptest.NewServer(http.HandlerFunc(manager.WebsocketHandler))
		defer server.Close()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))

		id := 0
		call := func(method string, params json.RawMessage) rpctypes.RPCResponse {
			t.Helper()
			id++
			req := rpctypes.NewRPCRequest(rpctypes.JSONRPCIntID(id), method, params)
			require.NoError(t, conn.WriteJSON(req))
			var response rpctypes.RPCResponse
			require.NoError(t, conn.ReadJSON(&response))
			require.Equal(t, req.ID, response.ID)
			return response
		}
		require.NotEmpty(t, contract.Positional)
		for _, tc := range contract.Positional {
			for _, method := range []string{"subscribe", "unsubscribe"} {
				raw := call(method, tc.Client)
				require.NotNil(t, raw.Error)
				require.Contains(t, raw.Error.Data, "expected 1 parameters")
				forwarded := call(method, tc.Node)
				require.Nil(t, forwarded.Error)
			}
		}
		require.NotEmpty(t, contract.ProxyKeyDifferences)
		for name, group := range contract.ProxyKeyDifferences {
			require.GreaterOrEqual(t, len(group), 2, name)
			for _, variant := range group[1:] {
				require.Nil(t, call("subscribe", group[0]).Error, name)
				require.Nil(t, call("unsubscribe", variant).Error, name)
			}
		}
	})
}
