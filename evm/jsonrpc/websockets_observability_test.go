package jsonrpc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/evm/rpc/pubsub"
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

func TestWebSocketSubscriptionGaugeDropsOnWorkerExit(t *testing.T) {
	logger := log.NewNopLogger()
	registry := prometheus.NewRegistry()
	bus := pubsub.NewEventBus(logger)
	logs := make(chan coretypes.ResultEvent)
	heads := make(chan coretypes.ResultEvent)
	defer close(heads)
	require.NoError(t, bus.AddTopic(evmEventsQuery, logs))
	require.NoError(t, bus.AddTopic(headerEventsQuery, heads))

	events := &EventSubscriber{
		EventBus: bus,
		Index: FilterIndex{
			filters.LogsSubscription:   make(map[gethrpc.ID]*Subscription),
			filters.BlocksSubscription: make(map[gethrpc.ID]*Subscription),
		},
		IndexMux: new(sync.RWMutex),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := &websocketsServer{
		logger:    logger,
		recorder:  rpcmetrics.New(registry),
		lifecycle: ctx,
		cancel:    cancel,
		api:       &pubSubAPI{events: events, logger: logger},
	}
	gateway := httptest.NewServer(server)
	defer gateway.Close()
	server.server = gateway.Config
	socket, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http"), nil)
	require.NoError(t, err)
	defer socket.Close()
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(5*time.Second)))

	call := func(id int, method string, params ...string) any {
		t.Helper()
		require.NoError(t, socket.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}))
		var response SubscriptionResponseJSON
		require.NoError(t, socket.ReadJSON(&response))
		require.Equal(t, float64(id), response.ID)
		return response.Result
	}
	checkGauge := func(want float64) error {
		families, err := registry.Gather()
		if err != nil {
			return err
		}
		for _, family := range families {
			if family.GetName() != "nibiru_websocket_active_subscriptions" {
				continue
			}
			for _, metric := range family.Metric {
				for _, label := range metric.Label {
					if label.GetName() == "server" && label.GetValue() == "evm_ws" {
						got := metric.GetGauge().GetValue()
						if got != want {
							return fmt.Errorf("active EVM subscriptions: got %v, want %v", got, want)
						}
						return nil
					}
				}
			}
		}
		return fmt.Errorf("active subscriptions gauge is missing")
	}

	logID, ok := call(1, "eth_subscribe", "logs").(string)
	require.True(t, ok)
	require.NotEmpty(t, call(2, "eth_subscribe", "newHeads"))
	require.NoError(t, checkGauge(2))

	close(logs)
	require.Eventually(t, func() bool { return checkGauge(1) == nil }, 2*time.Second, 10*time.Millisecond,
		"the logs worker exited while the socket was open")
	require.Equal(t, true, call(3, "eth_unsubscribe", logID))
	require.NoError(t, checkGauge(1))

	require.NoError(t, server.Close(t.Context()))
	require.NoError(t, checkGauge(0))
}
