package jsonrpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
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
}

func (n *eventNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := new(websocket.Upgrader).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	n.conn = conn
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
			n.subscribed[params.Query] = id
		default:
			delete(n.subscribed, params.Query)
		}
		err = conn.WriteJSON(reply)
		n.mu.Unlock()
		if err != nil {
			return
		}
	}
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
	if !ok {
		return
	}
	require.NoError(t, n.conn.WriteJSON(rpctypes.NewRPCSuccessResponse(id, &coretypes.ResultEvent{
		Query: evmEventsQuery,
		Data:  cmttypes.EventDataTx{TxResult: abci.TxResult{Result: abci.ExecTxResult{Data: data}}},
	})))
}

// newFiltersAPIOnNode connects the filter API to a node.
func newFiltersAPIOnNode(t *testing.T, onSubscribe func() error) (*FiltersAPI, *eventNode) {
	node := &eventNode{onSubscribe: onSubscribe, subscribed: make(map[string]rpctypes.JSONRPCIntID)}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	wsClient, err := rpcclient.NewWS(server.URL, "/websocket")
	require.NoError(t, err)
	require.NoError(t, wsClient.Start())
	t.Cleanup(func() { _ = wsClient.Stop() })
	backend := &Backend{cfg: config.Config{JSONRPC: config.JSONRPCConfig{FilterCap: 10}}}
	return NewImplFiltersAPI(log.NewNopLogger(), client.Context{}, wsClient, backend), node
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
