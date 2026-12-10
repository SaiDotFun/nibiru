package node

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/core"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestLiveFilterWebSocket(t *testing.T) {
	config := test.ResetTestRoot("live_filter")
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
	config.RPC.ListenAddress = "tcp://127.0.0.1:0"
	config.RPC.GRPCListenAddress = ""
	config.RPC.MaxSubscriptionsPerClient = 8
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	config.P2P.PexReactor = false
	config.Storage.DiscardABCIResponses = false
	config.Consensus.SkipTimeoutCommit = false
	config.Consensus.TimeoutCommit = 150 * time.Millisecond
	node := startSettlementTestNode(t, config)

	host := node.rpcListeners[0].Addr().String()
	addr := url.URL{Scheme: "ws", Host: host, Path: "/websocket"}
	socket, _, err := websocket.DefaultDialer.Dial(addr.String(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, socket.Close()) })
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(15*time.Second)))

	call := func(id int, method string, params any) {
		t.Helper()
		request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
		if params != nil {
			request["params"] = params
		}
		require.NoError(t, socket.WriteJSON(request))
	}
	read := func() (int, []byte, rpctypes.RPCResponse) {
		t.Helper()
		_, raw, err := socket.ReadMessage()
		require.NoError(t, err)
		var resp rpctypes.RPCResponse
		require.NoError(t, json.Unmarshal(raw, &resp))
		id, ok := resp.ID.(rpctypes.JSONRPCIntID)
		require.True(t, ok)
		return int(id), raw, resp
	}
	namedFilter := func(filter any) map[string]any { return map[string]any{"filter": filter} }
	for i, tc := range []struct {
		method string
		params any
		want   string
	}{
		{"subscribe", namedFilter(map[string]any{"blocks": true, "ignored": strings.Repeat("x", 16*1024)}), "maximum live filter length"},
		{"subscribe", namedFilter(eventsearch.LiveFilter{Any: slices.Repeat([]eventsearch.Filter{{Type: "x"}}, 17)}), "at most 16 entries"},
		{"subscribe", map[string]any{"query": "tm.event='Tx'", "filter": eventsearch.LiveFilter{Blocks: true}}, "exactly one of query or filter"},
		{"subscribe", map[string]any{"filter": eventsearch.LiveFilter{Blocks: true}, "slim": true}, "slim requires a string query"},
		{"subscribe", map[string]any{"query": "tx.height=2", "slim": true}, "tx.height = 2"},
		{"subscribe", []any{"fill.trader='alice'", true}, "expected 1 parameters"},
		{"subscribe", map[string]any{}, "exactly one of query or filter"},
		{"subscribe", nil, "exactly one of query or filter"},
		{"subscribe", namedFilter(json.RawMessage(`{"any":[{"type":"x","min_height":1}]}`)), "height bounds"},
		{"unsubscribe", []string{strings.Repeat("x", 513)}, "maximum query length"},
		{"unsubscribe", map[string]any{}, "exactly one of query or filter"},
	} {
		call(100+i, tc.method, tc.params)
		id, _, resp := read()
		require.Equal(t, 100+i, id)
		require.NotNil(t, resp.Error)
		require.ErrorContains(t, resp.Error, tc.want)
	}

	// A stream ID can be reused only after the old relay has stopped.
	{
		const streamID, unsubscribeID = 500, 501
		old := eventsearch.LiveFilter{Any: []eventsearch.Filter{{Type: "old-filter"}}}
		next := eventsearch.LiveFilter{Any: []eventsearch.Filter{{Type: "new-filter"}}}
		call(streamID, "subscribe", []string{"tm.event='unused'"})
		_, _, ack := read()
		require.Nil(t, ack.Error)
		call(streamID, "subscribe", namedFilter(old))
		_, _, collision := read()
		require.ErrorContains(t, collision.Error, "subscription ID 500 is already active")
		call(unsubscribeID, "unsubscribe_all", nil)
		_, _, ack = read()
		require.Nil(t, ack.Error)

		call(streamID, "subscribe", namedFilter(old))
		_, _, ack = read()
		require.Nil(t, ack.Error)
		call(streamID, "subscribe", namedFilter(next))
		_, _, collision = read()
		require.ErrorContains(t, collision.Error, "subscription ID 500 is already active")
		call(streamID, "subscribe", []string{"tm.event='unused'"})
		_, _, collision = read()
		require.ErrorContains(t, collision.Error, "subscription ID 500 is already active")

		for i := range 8 {
			require.NoError(t, node.eventBus.PublishEventNewBlockEvents(types.EventDataNewBlockEvents{
				Height: int64(900 + i), Time: time.Now(), Events: []abci.Event{{Type: "old-filter"}},
			}))
		}
		call(unsubscribeID, "unsubscribe", namedFilter(old))
		call(streamID, "subscribe", namedFilter(next))
		for {
			id, _, response := read()
			require.Nil(t, response.Error)
			if id == unsubscribeID {
				break
			}
			require.Equal(t, streamID, id)
		}
		id, _, ack := read()
		require.Equal(t, streamID, id)
		require.Nil(t, ack.Error)
		var result coretypes.ResultSubscribe
		require.NoError(t, cmtjson.Unmarshal(ack.Result, &result))
		require.Equal(t, next.String(), result.Query)
		for _, typ := range []string{"old-filter", "new-filter"} {
			require.NoError(t, node.eventBus.PublishEventNewBlockEvents(types.EventDataNewBlockEvents{
				Height: 1000, Time: time.Now(), Events: []abci.Event{{Type: typ}},
			}))
		}
		id, _, response := read()
		require.Equal(t, streamID, id)
		require.Nil(t, response.Error)
		var frame coretypes.ResultFilteredEvents
		require.NoError(t, cmtjson.Unmarshal(response.Result, &frame))
		require.Len(t, frame.Events, 1)
		require.Contains(t, frame.Events[0].Event, "new-filter")
		call(unsubscribeID, "unsubscribe", namedFilter(next))
		id, _, ack = read()
		require.Equal(t, unsubscribeID, id)
		require.Nil(t, ack.Error)
	}

	trader, status := settlementTestTrader, "filled"
	traderAttr := eventsearch.AttributeFilter{Key: "trader", Eq: &trader}
	settlements := eventsearch.LiveFilter{Blocks: true, Any: []eventsearch.Filter{
		{Type: settlementTestReqType, Phases: []string{eventsearch.PhaseTx}, Attributes: []eventsearch.AttributeFilter{traderAttr}},
		{Type: settlementTestFillType, Phases: []string{eventsearch.PhaseEndBlock}, Attributes: []eventsearch.AttributeFilter{traderAttr}},
		{Type: settlementTestVoidType, Phases: []string{eventsearch.PhaseEndBlock}, Attributes: []eventsearch.AttributeFilter{traderAttr}},
	}}
	splitAttrs := eventsearch.LiveFilter{Any: []eventsearch.Filter{{
		Type: settlementTestFillType, Attributes: []eventsearch.AttributeFilter{traderAttr, {Key: "status", Eq: &status}},
	}}}
	tick := eventsearch.LiveFilter{Blocks: true}
	const (
		settlementID = iota + 1
		splitID
		tickID
		headerID
		blockID
		slimID
	)
	const headerQuery = "tm.event='NewBlockHeader'"
	blockQuery := fmt.Sprintf("tm.event='NewBlockEvents' AND (%s.trader='%s' OR %s.trader='%s')",
		settlementTestFillType, trader, settlementTestVoidType, trader)
	slimParams := map[string]any{"query": blockQuery, "slim": true}
	call(settlementID, "subscribe", namedFilter(settlements))
	call(splitID, "subscribe", namedFilter(splitAttrs))
	call(tickID, "subscribe", namedFilter(tick))
	call(headerID, "subscribe", []string{headerQuery})
	call(blockID, "subscribe", map[string]any{"query": blockQuery, "slim": false})
	call(slimID, "subscribe", slimParams)

	var ticks []int64
	var live []eventsearch.ObjectEvent
	var liveFrames []coretypes.ResultFilteredEvents
	var slimFrames []coretypes.ResultFilteredEvents
	type frameBytes struct{ before, after int }
	type frameKey struct {
		id     int
		height int64
	}
	var structuredTxSize frameBytes
	sizes := make(map[frameKey]frameBytes)
	emptyCombinedSizes := make(map[int64]int)
	consume := func(id int, raw []byte, resp rpctypes.RPCResponse) {
		t.Helper()
		require.Nil(t, resp.Error)
		var height int64
		size := frameBytes{before: len(raw), after: len(raw)}
		switch id {
		case settlementID, splitID, tickID, slimID:
			require.NotContains(t, string(resp.Result), `"query":`)
			var frame coretypes.ResultFilteredEvents
			require.NoError(t, cmtjson.Unmarshal(resp.Result, &frame))
			var fields struct {
				Events []map[string]json.RawMessage `json:"events"`
			}
			require.NoError(t, json.Unmarshal(resp.Result, &fields))
			for _, event := range fields.Events {
				require.NotContains(t, event, "height")
				require.NotContains(t, event, "tx_hash")
			}
			if len(frame.Events) == 0 {
				require.NotContains(t, string(resp.Result), `"events":`)
			}
			// Serialize the previous shape using this exact frame's timestamp and ID.
			previous := struct {
				Height int64                     `json:"height,string"`
				Time   *time.Time                `json:"time,omitempty"`
				TxHash string                    `json:"tx_hash,omitempty"`
				Events []eventsearch.ObjectEvent `json:"events"`
			}{frame.Height, frame.Time, frame.TxHash, frame.ObjectEvents()}
			before := rpctypes.NewRPCSuccessResponse(resp.ID, previous)
			require.Nil(t, before.Error)
			wire, err := json.Marshal(before)
			require.NoError(t, err)
			size.before = len(wire)
			require.Less(t, size.after, size.before)
			height = frame.Height
			if frame.Time == nil {
				require.NotContains(t, string(resp.Result), `"time":`)
			} else {
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(resp.Result, &fields))
				require.NotContains(t, fields, "tx_hash")
			}
			switch id {
			case settlementID:
				if len(frame.Events) == 0 {
					require.NotNil(t, frame.Time)
					emptyCombinedSizes[height] = len(raw)
					break
				}
				liveFrames = append(liveFrames, frame)
				live = append(live, frame.ObjectEvents()...)
				if frame.TxHash != "" {
					structuredTxSize = size
					return
				}
			case slimID:
				require.NotEmpty(t, frame.Events)
				slimFrames = append(slimFrames, frame)
			case splitID:
				t.Fatalf("conditions on different events produced a frame: %s", raw)
			case tickID:
				require.NotNil(t, frame.Time)
				require.False(t, frame.Time.IsZero())
				require.Empty(t, frame.TxHash)
				require.Empty(t, frame.Events)
				if len(ticks) > 0 {
					require.Equal(t, ticks[len(ticks)-1]+1, height)
				}
				ticks = append(ticks, height)
			}
		case headerID, blockID:
			var frame coretypes.ResultEvent
			require.NoError(t, cmtjson.Unmarshal(resp.Result, &frame))
			if id == headerID {
				require.Equal(t, headerQuery, frame.Query)
				height = frame.Data.(types.EventDataNewBlockHeader).Header.Height
			} else {
				require.Equal(t, blockQuery, frame.Query)
				block := frame.Data.(types.EventDataNewBlockEvents)
				require.False(t, block.Time.IsZero())
				height = block.Height
			}
		default:
			t.Fatalf("unexpected response ID %d", id)
		}
		sizes[frameKey{id, height}] = size
	}

	acks := make(map[int]bool)
	for len(acks) < 6 {
		id, raw, resp := read()
		require.Nil(t, resp.Error)
		var result struct {
			Height json.RawMessage
			Data   json.RawMessage
			Query  string
		}
		require.NoError(t, json.Unmarshal(resp.Result, &result))
		if result.Height == nil && result.Data == nil {
			require.False(t, acks[id])
			switch id {
			case settlementID:
				require.Equal(t, settlements.String(), result.Query)
			case splitID:
				require.Equal(t, splitAttrs.String(), result.Query)
			case tickID:
				require.Equal(t, tick.String(), result.Query)
			case slimID:
				q, err := core.ParseSubscriptionQuery(blockQuery)
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("slim:%q", q.String()), result.Query)
			default:
				require.JSONEq(t, "{}", string(resp.Result))
			}
			acks[id] = true
			continue
		}
		consume(id, raw, resp)
	}

	env, err := node.ConfigureRPC()
	require.NoError(t, err)
	broadcast := func(tx string) int64 {
		t.Helper()
		committed, err := env.BroadcastTxCommit(&rpctypes.Context{}, types.Tx(tx))
		require.NoError(t, err)
		require.Zero(t, committed.CheckTx.Code)
		require.Zero(t, committed.TxResult.Code)
		return committed.Height
	}
	height := broadcast(settlementBothTx)
	bobHeight := broadcast(settlementBobTx)
	require.Greater(t, bobHeight, height)
	for len(liveFrames) < 2 || sizes[frameKey{tickID, bobHeight + 1}].after == 0 || emptyCombinedSizes[bobHeight] == 0 ||
		sizes[frameKey{headerID, height}].after == 0 || sizes[frameKey{blockID, height}].after == 0 ||
		sizes[frameKey{slimID, height}].after == 0 {
		consume(read())
	}
	require.GreaterOrEqual(t, len(ticks), 3)
	require.Len(t, liveFrames, 2)
	require.Len(t, live, 3)
	require.Equal(t, height, liveFrames[0].Height)
	require.Equal(t, height, liveFrames[1].Height)
	require.NotNil(t, liveFrames[0].Time)
	require.Empty(t, liveFrames[0].TxHash)
	require.Nil(t, liveFrames[1].Time)
	require.Equal(t, fmt.Sprintf("%X", types.Tx(settlementBothTx).Hash()), liveFrames[1].TxHash)
	require.Len(t, liveFrames[0].Events, 2)
	require.Len(t, liveFrames[1].Events, 1)
	require.Equal(t, []coretypes.ResultFilteredEvents{liveFrames[0]}, slimFrames)
	require.Equal(t, [4]int64{height, 2, 0, 0}, liveEventPosition(live[0]))
	require.Equal(t, [4]int64{height, 2, 0, 1}, liveEventPosition(live[1]))
	require.Equal(t, [4]int64{height, 1, 0, 2}, liveEventPosition(live[2]))
	for _, event := range live {
		for _, attrs := range event.Event {
			require.Len(t, attrs, 1)
			require.Equal(t, trader, attrs[0].Value)
		}
	}

	// Use differently ordered JSON to remove the same subscription.
	call(10, "unsubscribe", namedFilter(json.RawMessage(`{ "any": [], "blocks": true }`)))
	for {
		id, raw, resp := read()
		if id == 10 {
			require.Nil(t, resp.Error)
			break
		}
		consume(id, raw, resp)
	}

	lastHeight := ticks[len(ticks)-1]
	require.Eventually(t, func() bool {
		ranges, err := env.EventIndex.Coverage()
		return err == nil && slices.ContainsFunc(ranges, func(r eventsearch.HeightRange) bool {
			return r.MinHeight <= height && r.MaxHeight >= lastHeight
		})
	}, 10*time.Second, 25*time.Millisecond)
	http, err := rpcclient.New("http://" + host)
	require.NoError(t, err)
	var indexed []eventsearch.ObjectEvent
	for _, entry := range settlements.Any {
		entry.MinHeight, entry.MaxHeight = height, lastHeight
		var page eventsearch.ObjectPage
		_, err := http.Call(t.Context(), "event_search", map[string]any{"filter": entry}, &page)
		require.NoError(t, err)
		require.Equal(t, []eventsearch.HeightRange{{MinHeight: height, MaxHeight: lastHeight}}, page.Coverage)
		require.Empty(t, page.NextCursor)
		indexed = append(indexed, page.Events...)
	}
	for _, events := range [][]eventsearch.ObjectEvent{live, indexed} {
		slices.SortFunc(events, func(a, b eventsearch.ObjectEvent) int {
			pa, pb := liveEventPosition(a), liveEventPosition(b)
			return slices.CompareFunc(pa[:], pb[:], cmp.Compare[int64])
		})
	}
	require.Equal(t, indexed, live)
	t.Logf("JSON-RPC frame bytes before/after at height %d", height)
	for _, entry := range []struct {
		name string
		size frameBytes
	}{
		{"NewBlockHeader", sizes[frameKey{headerID, height}]},
		{"string query", sizes[frameKey{blockID, height}]},
		{"slim query", sizes[frameKey{slimID, height}]},
		{"structured filter", sizes[frameKey{settlementID, height}]},
		{"empty tick", sizes[frameKey{tickID, height}]},
		{"structured filter tx", structuredTxSize},
	} {
		t.Logf("%s: %d/%d", entry.name, entry.size.before, entry.size.after)
	}
	require.LessOrEqual(t, emptyCombinedSizes[bobHeight], 150)
	t.Logf("Combined trader filter empty tick: %d JSON-RPC bytes at height %d", emptyCombinedSizes[bobHeight], bobHeight)

	// A matching message after Bob's block confirms that his events did not
	// appear earlier on the slim stream.
	markerHeight := broadcast(settlementFillTx)
	for len(slimFrames) < 2 {
		consume(read())
	}
	require.Equal(t, markerHeight, slimFrames[1].Height)
	call(11, "unsubscribe", slimParams)
	for {
		id, raw, response := read()
		if id == 11 {
			require.Nil(t, response.Error)
			break
		}
		consume(id, raw, response)
	}
	markerHeight = broadcast(settlementCancelTx)
	for sizes[frameKey{blockID, markerHeight}].after == 0 {
		consume(read())
	}
	call(12, "unsubscribe", slimParams)
	for {
		id, raw, response := read()
		if id == 12 {
			require.ErrorContains(t, response.Error, "subscription not found")
			break
		}
		consume(id, raw, response)
	}
	require.Len(t, slimFrames, 2)

	client, err := rpcclient.NewWS("tcp://"+host, "/websocket")
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { require.NoError(t, client.Stop()) })
	require.NoError(t, client.SubscribeFilter(t.Context(), tick))
	require.NoError(t, client.UnsubscribeFilter(t.Context(), tick))
	ackCount := 0
	timeout := time.After(3 * time.Second)
	for ackCount < 2 {
		select {
		case resp := <-client.ResponsesCh:
			require.Nil(t, resp.Error)
			var ack coretypes.ResultSubscribe
			require.NoError(t, json.Unmarshal(resp.Result, &ack))
			if ack.Query == tick.String() || string(resp.Result) == "{}" {
				ackCount++
			}
		case <-timeout:
			t.Fatal("timed out waiting for WS client acknowledgments")
		}
	}
}

func liveEventPosition(event eventsearch.ObjectEvent) [4]int64 {
	phase := slices.Index([]string{eventsearch.PhaseBeginBlock, eventsearch.PhaseTx, eventsearch.PhaseEndBlock}, event.Phase)
	var txIndex int64
	if event.TxIndex != nil {
		txIndex = int64(*event.TxIndex)
	}
	return [4]int64{event.Height, int64(phase), txIndex, int64(event.EventIndex)}
}
