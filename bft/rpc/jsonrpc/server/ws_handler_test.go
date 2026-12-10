package server

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	s := newWSServer(false)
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

func TestWebsocketCompressionOffers(t *testing.T) {
	s := newWSServer(true)
	defer s.Close()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	for _, tc := range []struct {
		name    string
		offers  []string
		accepts bool
	}{
		{name: "browser offer", offers: []string{"permessage-deflate; client_max_window_bits"}, accepts: true},
		{name: "quoted client window", offers: []string{`permessage-deflate; client_max_window_bits="12"`}, accepts: true},
		{name: "escaped client window", offers: []string{`permessage-deflate; client_max_window_bits="\1\2"`}, accepts: true},
		{name: "escaped client window out of range", offers: []string{`permessage-deflate; client_max_window_bits="\1\6"`}},
		{name: "server window required", offers: []string{"permessage-deflate; server_max_window_bits=10"}},
		{name: "compatible alternative", offers: []string{`permessage-deflate; server_max_window_bits=10, permessage-deflate; client_max_window_bits="12"`}, accepts: true},
		{name: "compatible second header", offers: []string{"permessage-deflate; server_max_window_bits=10", "permessage-deflate"}, accepts: true},
		{name: "unknown parameter", offers: []string{"permessage-deflate; unknown"}},
		{name: "duplicate parameter", offers: []string{"permessage-deflate; client_max_window_bits; client_max_window_bits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use the wire spelling to set a custom offer in the Gorilla dialer.
			header := http.Header{"Sec-WebSocket-Extensions": tc.offers}
			conn, resp, err := dialer.Dial("ws://"+s.Listener.Addr().String()+"/websocket", header)
			require.NoError(t, err)
			defer conn.Close()
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
			if tc.accepts {
				require.Contains(t, resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")
			} else {
				require.Empty(t, resp.Header.Get("Sec-WebSocket-Extensions"))
			}
		})
	}
}

func newWSServer(compression bool) *httptest.Server {
	funcMap := map[string]*RPCFunc{
		"c": NewWSRPCFunc(func(ctx *types.Context, s string, i int) (string, error) { return "foo", nil }, "s,i"),
	}
	wm := NewWebsocketManager(funcMap)
	wm.EnableCompression = compression
	wm.SetLogger(log.TestingLogger())

	mux := http.NewServeMux()
	mux.HandleFunc("/websocket", wm.WebsocketHandler)

	return httptest.NewServer(mux)
}
