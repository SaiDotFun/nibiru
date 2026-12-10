package server

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	types "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

func TestReadWSRequestLimit(t *testing.T) {
	const request = `{"jsonrpc":"2.0","id":1,"method":"status"}`
	body := request + strings.Repeat("\n", 128)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	for _, tc := range []struct {
		name  string
		limit int64
		fits  bool
	}{
		{name: "unlimited", fits: true},
		{name: "below limit", limit: int64(len(body) + 1), fits: true},
		{name: "at limit", limit: int64(len(body)), fits: true},
		{name: "JSON exceeds limit", limit: int64(len(request) - 1)},
		{name: "trailing whitespace exceeds limit", limit: int64(len(body) - 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := gzip.NewReader(bytes.NewReader(compressed.Bytes()))
			require.NoError(t, err)
			defer reader.Close()
			got, err := readWSRequest(reader, tc.limit)
			if tc.fits {
				require.NoError(t, err)
				require.Equal(t, "status", got.Method)
				return
			}
			var sizeErr *http.MaxBytesError
			require.ErrorAs(t, err, &sizeErr)
			require.Equal(t, tc.limit, sizeErr.Limit)
		})
	}
}

func TestWebsocketManagerHandler(t *testing.T) {
	s := newWSServer()
	defer s.Close()

	// check upgrader works
	d := websocket.Dialer{}
	c, dialResp, err := d.Dial("ws://"+s.Listener.Addr().String()+"/websocket", nil)
	require.NoError(t, err)

	if got, want := dialResp.StatusCode, http.StatusSwitchingProtocols; got != want {
		t.Errorf("dialResp.StatusCode = %d, want %d", got, want)
	}

	// check basic functionality works
	req, err := types.MapToRequest(
		types.JSONRPCStringID("TestWebsocketManager"),
		"c",
		map[string]interface{}{"s": "a", "i": 10},
	)
	require.NoError(t, err)
	err = c.WriteJSON(req)
	require.NoError(t, err)

	var resp types.RPCResponse
	err = c.ReadJSON(&resp)
	require.NoError(t, err)
	require.Nil(t, resp.Error)
	dialResp.Body.Close()
}

func newWSServer() *httptest.Server {
	funcMap := map[string]*RPCFunc{
		"c": NewWSRPCFunc(func(ctx *types.Context, s string, i int) (string, error) { return "foo", nil }, "s,i"),
	}
	wm := NewWebsocketManager(funcMap)
	wm.SetLogger(log.TestingLogger())

	mux := http.NewServeMux()
	mux.HandleFunc("/websocket", wm.WebsocketHandler)

	return httptest.NewServer(mux)
}
