package jsonrpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
)

func TestWebsocketShutdownCancelsForwardedCalls(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the request to EOF before waiting for cancellation.
		var body [1024]byte
		for {
			if _, err := r.Body.Read(body[:]); err != nil {
				break
			}
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(5 * time.Second):
		}
	}))
	defer backend.Close()

	registry := prometheus.NewRegistry()
	recorder := rpcmetrics.New(registry)
	lifecycle, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := &websocketsServer{
		rpcAddr:    strings.TrimPrefix(backend.URL, "http://"),
		httpClient: backend.Client(),
		logger:     log.NewNopLogger(),
		recorder:   recorder,
		lifecycle:  lifecycle,
		cancel:     cancel,
	}
	gateway := httptest.NewServer(server)
	defer gateway.Close()
	server.server = gateway.Config

	socket, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if err := socket.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("forwarded request did not start")
	}
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if err := server.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("forwarded request survived shutdown")
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "nibiru_websocket_active_connections" {
			continue
		}
		for _, value := range family.Metric {
			if got := value.GetGauge().GetValue(); got != 0 {
				t.Fatalf("active WebSocket gauge is %v after shutdown", got)
			}
		}
	}
}
