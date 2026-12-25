package jsonrpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtpubsub "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	cmtrpccoretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpcserver "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc/pubsub"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// eventNode is the event connection of a node. Like a node, it sends an event
// only to queries that are subscribed when the event happens.
type eventNode struct {
	// onSubscribe runs before the node subscribes. An error refuses the request.
	onSubscribe func() error

	mu         sync.Mutex
	conn       *websocket.Conn
	subscribed map[string]rpctypes.JSONRPCIntID
	canceled   map[string]bool // still in subscribed, but without events
	requests   int             // subscribe requests that onSubscribe did not refuse
	// alreadyReplies is the number of next subscribe requests that the node
	// refuses, because it still ends a canceled subscription.
	alreadyReplies int
}

func (n *eventNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	n.mu.Lock()
	n.conn = conn
	n.subscribed = make(map[string]rpctypes.JSONRPCIntID)
	n.canceled = make(map[string]bool)
	n.mu.Unlock()
	for {
		var request rpctypes.RPCRequest
		if conn.ReadJSON(&request) != nil {
			return
		}
		var params struct{ Query string }
		if json.Unmarshal(request.Params, &params) != nil {
			return
		}
		id := request.ID.(rpctypes.JSONRPCIntID)
		if request.Method == "subscribe" {
			err = n.onSubscribe()
		}
		n.mu.Lock()
		reply := rpctypes.NewRPCSuccessResponse(id, &coretypes.ResultSubscribe{})
		switch {
		case err != nil:
			reply = rpctypes.RPCInternalError(id, err)
		case request.Method == "subscribe":
			n.requests++
			if _, ok := n.subscribed[params.Query]; ok || n.alreadyReplies > 0 {
				n.alreadyReplies = max(0, n.alreadyReplies-1)
				reply = rpctypes.RPCInternalError(id, cmtpubsub.ErrAlreadySubscribed)
			} else {
				n.subscribed[params.Query] = id
			}
		default:
			if _, ok := n.subscribed[params.Query]; !ok {
				reply = rpctypes.RPCInternalError(id, cmtpubsub.ErrSubscriptionNotFound)
			}
			delete(n.subscribed, params.Query)
			delete(n.canceled, params.Query)
		}
		err = conn.WriteJSON(reply)
		n.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// dropConnection closes the connection without a WebSocket close message.
func (n *eventNode) dropConnection(t *testing.T) {
	n.mu.Lock()
	defer n.mu.Unlock()
	require.NoError(t, n.conn.UnderlyingConn().Close())
	clear(n.subscribed)
}

// cancelSubscription ends the subscription to evmEventsQuery. Like a node, it
// keeps the entry until the client unsubscribes.
func (n *eventNode) cancelSubscription(t *testing.T, alreadyReplies int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	id, ok := n.subscribed[evmEventsQuery]
	require.True(t, ok)
	n.canceled[evmEventsQuery] = true
	n.alreadyReplies = alreadyReplies
	require.NoError(t, n.conn.WriteJSON(rpctypes.RPCServerError(id, errors.New("subscription was canceled"))))
}

func (n *eventNode) isSubscribed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.subscribed[evmEventsQuery]
	return ok && !n.canceled[evmEventsQuery]
}

func (n *eventNode) requireSubscribed(t *testing.T) {
	require.Eventually(t, n.isSubscribed, 10*time.Second, time.Millisecond, "the node is not subscribed")
}

// publishTx sends a transaction with one log, whose index is logIndex.
func (n *eventNode) publishTx(t *testing.T, logIndex uint64) {
	n.publish(t, &evm.MsgEthereumTxResponse{Logs: []evm.Log{{Index: logIndex}}})
}

func (n *eventNode) publish(t *testing.T, response proto.Message) {
	value, err := proto.Marshal(response)
	require.NoError(t, err)
	n.publishValue(t, value)
}

func (n *eventNode) publishValue(t *testing.T, value []byte) {
	data, err := proto.Marshal(&sdk.TxMsgData{MsgResponses: []*codectypes.Any{{Value: value}}})
	require.NoError(t, err)
	n.mu.Lock()
	defer n.mu.Unlock()
	id, ok := n.subscribed[evmEventsQuery]
	if !ok || n.canceled[evmEventsQuery] {
		return
	}
	require.NoError(t, n.conn.WriteJSON(rpctypes.NewRPCSuccessResponse(id, &coretypes.ResultEvent{
		Query: evmEventsQuery,
		Data:  cmttypes.EventDataTx{TxResult: abci.TxResult{Result: abci.ExecTxResult{Data: data}}},
	})))
}

// newFiltersAPIOnNode connects the filter API to a node.
func newFiltersAPIOnNode(t *testing.T, onSubscribe func() error, options ...func(*rpcclient.WSClient)) (*FiltersAPI, *eventNode) {
	node := &eventNode{onSubscribe: onSubscribe, subscribed: make(map[string]rpctypes.JSONRPCIntID)}
	return newFiltersAPI(t, node, options...), node
}

func newFiltersAPI(t *testing.T, node http.Handler, options ...func(*rpcclient.WSClient)) *FiltersAPI {
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	wsClient, err := rpcclient.NewWS(server.URL, "/websocket", options...)
	require.NoError(t, err)
	require.NoError(t, wsClient.Start())
	t.Cleanup(func() { _ = wsClient.Stop() })
	backend := &Backend{cfg: config.Config{JSONRPC: config.JSONRPCConfig{FilterCap: 10}}}
	return NewImplFiltersAPI(log.NewNopLogger(), client.Context{}, wsClient, backend)
}

// requireLogs polls the filter until it has returned the logs 0 to want-1.
func requireLogs(t *testing.T, api *FiltersAPI, id gethrpc.ID, want int) {
	var got []uint
	deadline := time.Now().Add(20 * time.Second)
	for len(got) < want && time.Now().Before(deadline) {
		changes, err := api.GetFilterChanges(id)
		require.NoError(t, err)
		for _, l := range changes.([]*gethcore.Log) {
			got = append(got, l.Index)
		}
		time.Sleep(time.Millisecond)
	}
	require.Len(t, got, want)
	for i, index := range got {
		require.EqualValues(t, i, index)
	}
}

func TestFilterReceivesEventsFromItsStart(t *testing.T) {
	api, node := newFiltersAPIOnNode(t, func() error {
		time.Sleep(100 * time.Millisecond) // a busy node
		return nil
	})
	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	const txs = 200 // less than the buffer of a subscriber
	for i := range uint64(txs) {
		node.publishTx(t, i)
	}
	requireLogs(t, api, id, txs)
}

func TestFilterContinuesAfterUnreadableTx(t *testing.T) {
	api, node := newFiltersAPIOnNode(t, func() error { return nil })
	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	node.publishValue(t, []byte{0xff})
	node.publishTx(t, 0)
	requireLogs(t, api, id, 1)
}

func TestSubscribersWaitForTheSameConfirmation(t *testing.T) {
	asked, reply := make(chan struct{}), make(chan struct{})
	api, _ := newFiltersAPIOnNode(t, func() error {
		close(asked) // panics on a second request for the query
		<-reply
		return nil
	})
	results := make(chan error, 2)
	subscribe := func() {
		_, _, err := api.events.SubscribeLogs(filters.FilterCriteria{})
		results <- err
	}
	go subscribe()
	<-asked
	go subscribe()
	select {
	case <-results:
		require.Fail(t, "subscribed before the node confirmed")
	case <-time.After(100 * time.Millisecond):
	}
	close(reply)
	require.NoError(t, <-results)
	require.NoError(t, <-results)
}

func TestNewFilterReportsRefusedSubscription(t *testing.T) {
	calls := 0
	api, node := newFiltersAPIOnNode(t, func() error {
		if calls++; calls == 1 {
			return errors.New("too many subscriptions")
		}
		return nil
	})
	_, err := api.NewFilter(filters.FilterCriteria{})
	require.ErrorContains(t, err, "too many subscriptions")
	require.Empty(t, api.events.EventBus.Topics())

	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	node.publishTx(t, 0)
	requireLogs(t, api, id, 1)
}

func TestNewFilterReportsMissingConfirmation(t *testing.T) {
	old := subscribeTimeout
	subscribeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { subscribeTimeout = old })

	calls := 0
	late := make(chan struct{})
	api, node := newFiltersAPIOnNode(t, func() error {
		if calls++; calls == 1 {
			<-late
		}
		return nil
	})
	_, err := api.NewFilter(filters.FilterCriteria{})
	require.ErrorContains(t, err, fmt.Sprintf("no confirmation from the node within %s", subscribeTimeout))
	require.Empty(t, api.events.EventBus.Topics())

	// The late subscription does not get in the way of the next one.
	close(late)
	subscribeTimeout = old
	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	node.publishTx(t, 0)
	requireLogs(t, api, id, 1)
}

// While the node has not confirmed a new filter, the others stay usable. The
// limit holds even if the last place is taken during the wait.
func TestFiltersStayUsableDuringSubscription(t *testing.T) {
	asked, reply := make(chan struct{}, 1), make(chan struct{})
	calls := 0
	api, _ := newFiltersAPIOnNode(t, func() error {
		if calls++; calls == 2 {
			asked <- struct{}{}
			<-reply
		}
		return nil
	})
	api.backend.cfg.JSONRPC.FilterCap = 2
	first, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)

	blockFilter := make(chan gethrpc.ID, 1)
	go func() { blockFilter <- api.NewBlockFilter() }()
	<-asked

	polled := make(chan error, 1)
	go func() {
		_, err := api.GetFilterChanges(first)
		polled <- err
	}()
	select {
	case err := <-polled:
		require.NoError(t, err)
	case <-time.After(5 * time.Second): // less than subscribeTimeout
		require.Fail(t, "a new filter blocks the others")
	}
	_, err = api.NewFilter(filters.FilterCriteria{}) // takes the last place
	require.NoError(t, err)

	close(reply)
	require.Equal(t, gethrpc.ID("error creating block filter: max limit reached"), <-blockFilter)
	_, err = api.NewFilter(filters.FilterCriteria{})
	require.EqualError(t, err, "error creating filter: max limit reached")
}

func TestFiltersReceiveEventsAfterReconnect(t *testing.T) {
	api, node := newFiltersAPIOnNode(t, func() error { return nil })
	existing, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)

	node.dropConnection(t)
	node.requireSubscribed(t)
	added, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	node.publishTx(t, 0)
	requireLogs(t, api, existing, 1)
	requireLogs(t, api, added, 1)
}

// The new filter finds the topic of the uninstalled one, which closes while the
// new one waits for the index.
func TestNewFilterWhileTopicCloses(t *testing.T) {
	api, node := newFiltersAPIOnNode(t, func() error { return nil })
	first, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)

	node.dropConnection(t)
	require.Eventually(t, api.events.TmWSClient.IsReconnecting, 5*time.Second, time.Millisecond)
	require.True(t, api.UninstallFilter(first))
	require.Eventually(t, func() bool {
		if api.events.IndexMux.TryRLock() {
			api.events.IndexMux.RUnlock()
			return false
		}
		return true
	}, 5*time.Second, time.Millisecond, "the topic does not close")

	second, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	node.publishTx(t, 0)
	requireLogs(t, api, second, 1)
}

// failingConn fails writes while fail is set.
type failingConn struct {
	net.Conn
	fail *atomic.Bool
}

func (c failingConn) Write(b []byte) (int, error) {
	if c.fail.Load() {
		return 0, errors.New("write failed")
	}
	return c.Conn.Write(b)
}

// The client sends a request again after the reconnect if the write failed, even
// if the subscriber has given up on it.
func TestNewFilterAfterReconnectLongerThanLimit(t *testing.T) {
	old := subscribeTimeout
	subscribeTimeout = 200 * time.Millisecond // a reconnect takes at least 1 s
	t.Cleanup(func() { subscribeTimeout = old })

	var fail atomic.Bool
	api, node := newFiltersAPIOnNode(t, func() error { return nil }, func(c *rpcclient.WSClient) {
		dial := c.Dialer
		c.Dialer = func(network, addr string) (net.Conn, error) {
			conn, err := dial(network, addr)
			return failingConn{conn, &fail}, err
		}
	})
	fail.Store(true)
	_, err := api.NewFilter(filters.FilterCriteria{})
	require.ErrorIs(t, err, errNoConfirmation)

	fail.Store(false)
	node.requireSubscribed(t)
	subscribeTimeout = old
	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	node.publishTx(t, 0)
	requireLogs(t, api, id, 1)
}

func TestFilterReceivesEventsAfterCanceledSubscription(t *testing.T) {
	for name, alreadyReplies := range map[string]int{
		"ended":        0,
		"still ending": 1,
	} {
		t.Run(name, func(t *testing.T) {
			api, node := newFiltersAPIOnNode(t, func() error { return nil })
			id, err := api.NewFilter(filters.FilterCriteria{})
			require.NoError(t, err)

			node.cancelSubscription(t, alreadyReplies)
			node.requireSubscribed(t)
			node.publishTx(t, 0)
			requireLogs(t, api, id, 1)
		})
	}
}

// This test uses the handlers and the event bus of a real node.
func TestFilterReceivesEventsAfterNodeCancels(t *testing.T) {
	bus := cmttypes.NewEventBus()
	require.NoError(t, bus.Start())
	t.Cleanup(func() { _ = bus.Stop() })
	config := *cmtcfg.DefaultRPCConfig()
	config.SubscriptionBufferSize = 1
	env := &cmtrpccoretypes.Environment{EventBus: bus, Config: config, Logger: log.NewNopLogger()}
	manager := rpcserver.NewWebsocketManager(env.GetRoutes(), rpcserver.WriteChanCapacity(100_000))
	manager.SetLogger(log.NewNopLogger())
	api := newFiltersAPI(t, http.HandlerFunc(manager.WebsocketHandler))
	id := api.NewBlockFilter()
	require.Len(t, api.events.EventBus.Topics(), 1, id)

	var height int64
	publish := func() gethcommon.Hash {
		height++
		header := cmttypes.Header{Height: height, ValidatorsHash: make([]byte, 32)}
		require.NoError(t, bus.PublishEventNewBlockHeader(cmttypes.EventDataNewBlockHeader{Header: header}))
		return gethcommon.BytesToHash(header.Hash())
	}
	// The second subscribe request shows that the node has canceled the first.
	deadline := time.Now().Add(20 * time.Second)
	for api.events.lastSubscribeID.Load() < 2 {
		require.True(t, time.Now().Before(deadline), "the node did not cancel")
		for range 500 {
			publish()
		}
		time.Sleep(10 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		want := publish()
		time.Sleep(20 * time.Millisecond)
		changes, err := api.GetFilterChanges(id)
		require.NoError(t, err)
		return slices.Contains(changes.([]gethcommon.Hash), want)
	}, 10*time.Second, 10*time.Millisecond, "no events after the cancellation")
}

// A node that refuses to renew a subscription is asked again after a pause of
// one second, and then of two.
func TestRenewalPauseGrows(t *testing.T) {
	var calls atomic.Int32
	api, node := newFiltersAPIOnNode(t, func() error {
		if n := calls.Add(1); n == 2 || n == 3 {
			return errors.New("too many subscriptions")
		}
		return nil
	})
	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)

	start := time.Now()
	node.cancelSubscription(t, 0)
	node.requireSubscribed(t)
	require.GreaterOrEqual(t, time.Since(start), 3*time.Second)
	require.EqualValues(t, 4, calls.Load())
	node.publishTx(t, 0)
	requireLogs(t, api, id, 1)
}

func TestClosedTopicIsNotRenewed(t *testing.T) {
	api, node := newFiltersAPIOnNode(t, func() error { return nil })
	id, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	require.True(t, api.UninstallFilter(id))
	require.Eventually(t, func() bool { return !node.isSubscribed() }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return len(api.events.EventBus.Topics()) == 0 }, 5*time.Second, time.Millisecond)

	require.NoError(t, api.events.renewTopic(evmEventsQuery, false))
	require.NoError(t, api.events.renewTopic(evmEventsQuery, true))
	node.mu.Lock()
	defer node.mu.Unlock()
	require.Equal(t, 1, node.requests)
}

// The first filter of a query is refused, because another one takes the last
// place while the node confirms it.
func TestRefusedFirstFilterDoesNotKeepTopic(t *testing.T) {
	asked, reply := make(chan struct{}, 1), make(chan struct{})
	calls := 0
	api, node := newFiltersAPIOnNode(t, func() error {
		if calls++; calls == 1 {
			asked <- struct{}{}
			<-reply
		}
		return nil
	})
	api.backend.cfg.JSONRPC.FilterCap = 1
	results := make(chan error, 2)
	ids := make(chan gethrpc.ID, 2)
	newFilter := func() {
		id, err := api.NewFilter(filters.FilterCriteria{})
		if err == nil {
			ids <- id
		}
		results <- err
	}
	go newFilter()
	<-asked
	// Take the only place, as a filter of another query would.
	api.filtersMu.Lock()
	api.filters["other"] = nil
	api.filtersMu.Unlock()
	close(reply)
	require.ErrorIs(t, <-results, errFilterLimit)
	api.filtersMu.Lock()
	delete(api.filters, "other")
	api.filtersMu.Unlock()

	newFilter()
	require.NoError(t, <-results)
	require.True(t, api.UninstallFilter(<-ids))
	require.Eventually(t, func() bool { return !node.isSubscribed() }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return len(api.events.EventBus.Topics()) == 0 }, 5*time.Second, time.Millisecond)
}

func TestUninstallFirstFilterKeepsOthers(t *testing.T) {
	api, node := newFiltersAPIOnNode(t, func() error { return nil })
	first, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)
	second, err := api.NewFilter(filters.FilterCriteria{})
	require.NoError(t, err)

	api.filtersMu.Lock()
	uninstalled := api.filters[first].s.Error()
	api.filtersMu.Unlock()
	require.True(t, api.UninstallFilter(first))
	<-uninstalled
	node.publishTx(t, 0)
	requireLogs(t, api, second, 1)
}

// leaveRecorder reports each subscriber that leaves the event bus.
type leaveRecorder struct {
	pubsub.EventBus
	left chan struct{}
}

func (r leaveRecorder) Subscribe(name string) (<-chan coretypes.ResultEvent, pubsub.UnsubscribeFunc, error) {
	ch, unsubscribe, err := r.EventBus.Subscribe(name)
	return ch, func() {
		unsubscribe()
		r.left <- struct{}{}
	}, err
}

func TestUninstallEndsPendingTxWorker(t *testing.T) {
	api, _ := newFiltersAPIOnNode(t, func() error { return nil })
	left := make(chan struct{}, 2)
	api.events.EventBus = leaveRecorder{api.events.EventBus, left}
	first := api.NewPendingTransactionFilter()
	second := api.NewPendingTransactionFilter()

	// The topic stays open for the second filter.
	require.True(t, api.UninstallFilter(first))
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the worker did not return")
	}
	_, err := api.GetFilterChanges(second)
	require.NoError(t, err)
	require.Empty(t, left)
}
