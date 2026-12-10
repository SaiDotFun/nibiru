package core

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type slimTestPredicate struct{ kind, eventType, key, value string }

type slimTestRow struct {
	phase string
	index uint32
	id    string
}

type slimTestDelivery struct {
	height int64
	rows   []slimTestRow
}

// Compare the actual RPC relays. The last publication matches both modes and
// bounds each stream, so a missing or extra delivery fails without an idle wait.
func TestSlimSubscriptionMatchesRegularDelivery(t *testing.T) {
	env, conn := newSlimTestRPC(t)
	rng := rand.New(rand.NewPCG(42, 17))
	kinds := []string{types.EventTx, types.EventNewBlockEvents}
	for trial := range 200 {
		first := slimTestPredicate{kinds[rng.IntN(len(kinds))], "trade", "a", strconv.Itoa(rng.IntN(3))}
		second := slimTestPredicate{kinds[rng.IntN(len(kinds))], "order", "id", strconv.Itoa(rng.IntN(3))}
		input := fmt.Sprintf("(tm.event='%s' AND trade.a='%s') OR (tm.event='%s' AND order.id='%s')",
			first.kind, first.value, second.kind, second.value)
		for id, slim := range []bool{false, true} {
			_, err := env.Subscribe(conn.request(id+1), &input, nil, slim)
			require.NoError(t, err)
		}

		for i, publication := range []string{types.EventTx, types.EventNewBlock, types.EventNewBlockEvents} {
			events := []abci.Event{
				{Type: "trade.a", Attributes: []abci.EventAttribute{{Key: "noise", Value: first.value}}},
				{Type: "order", Attributes: []abci.EventAttribute{{Key: "id.more", Value: second.value}}},
			}
			for row := range 2 + rng.IntN(8) {
				ev := abci.Event{Type: []string{"trade", "order", "other"}[rng.IntN(3)]}
				ev.Attributes = []abci.EventAttribute{
					{Key: "a", Value: strconv.Itoa(rng.IntN(3))},
					{Key: "id", Value: strconv.Itoa(rng.IntN(3))},
					{Key: "a", Value: strconv.Itoa(rng.IntN(3))},
					{Key: "row", Value: strconv.Itoa(row)},
					{Key: "mode", Value: []string{"BeginBlock", "EndBlock"}[rng.IntN(2)]},
				}
				events = append(events, ev)
			}
			if trial%4 == 0 {
				events = append(events,
					abci.Event{Type: "tm", Attributes: []abci.EventAttribute{{Key: "event", Value: first.kind}}},
					abci.Event{Type: first.eventType, Attributes: []abci.EventAttribute{
						{Key: first.key, Value: first.value}, {Key: "row", Value: "application kind"},
					}},
				)
			}
			publishSlimTestEvents(t, env.EventBus, publication, int64(i+1), events)
		}
		const marker = 4
		publishSlimTestEvents(t, env.EventBus, first.kind, marker, []abci.Event{{
			Type: first.eventType, Attributes: []abci.EventAttribute{{Key: first.key, Value: first.value}, {Key: "row", Value: "marker"}},
		}, {
			Type: first.eventType, Attributes: []abci.EventAttribute{{Key: first.key, Value: "unmatched"}, {Key: "row", Value: "other trader"}},
		}})

		var want, got []slimTestDelivery
		regularDone, slimDone := false, false
		for !regularDone || !slimDone {
			response := conn.read(t)
			switch response.ID {
			case rpctypes.JSONRPCIntID(1):
				var regular ctypes.ResultEvent
				require.NoError(t, cmtjson.Unmarshal(response.Result, &regular))
				height, rows := slimRowsFromRegular(t, regular, first, second)
				want = append(want, slimTestDelivery{height, rows})
				regularDone = height == marker
			case rpctypes.JSONRPCIntID(2):
				var frame ctypes.ResultFilteredEvents
				require.NoError(t, cmtjson.Unmarshal(response.Result, &frame))
				var rows []slimTestRow
				for _, event := range frame.Events {
					for _, attrs := range event.Event {
						id := slices.IndexFunc(attrs, func(attr abci.EventAttribute) bool { return attr.Key == "row" })
						require.NotEqual(t, -1, id, "unexpected row in %s", input)
						rows = append(rows, slimTestRow{event.Phase, event.EventIndex, attrs[id].Value})
					}
				}
				got = append(got, slimTestDelivery{frame.Height, rows})
				slimDone = frame.Height == marker
			default:
				t.Fatalf("unexpected response ID %v", response.ID)
			}
		}
		require.Equal(t, want, got, "trial %d, query %s", trial, input)
		_, err := env.UnsubscribeAll(conn.request(3))
		require.NoError(t, err)
	}
}

func TestSlimSubscriptionMatchesRegularAdmission(t *testing.T) {
	input := "tm.event='Tx' AND trade.a='1'"
	regular, err := subscriptionQuery(&input, nil, false, false)
	require.NoError(t, err)
	slim, err := subscriptionQuery(&input, nil, true, false)
	require.NoError(t, err)
	for _, kinds := range [][]string{
		{types.EventNewBlockEvents},
		{types.EventNewBlock},
		{types.EventTx},
		{types.EventTx, types.EventNewBlock},
	} {
		events := map[string][]string{"tm.event": kinds, "trade.a": {"1"}}
		want, err := regular.Matches(events)
		require.NoError(t, err)
		got, err := slim.Matches(events)
		require.NoError(t, err)
		require.Equal(t, want, got, "message kinds %v", kinds)
	}
}

// The row oracle uses the regular message's raw events and the generated
// predicates. It does not call the live filter or reuse its phase splitter.
func slimRowsFromRegular(t *testing.T, regular ctypes.ResultEvent, predicates ...slimTestPredicate) (int64, []slimTestRow) {
	t.Helper()
	var height int64
	var events []abci.Event
	var tx bool
	switch data := regular.Data.(type) {
	case types.EventDataTx:
		height, events, tx = data.Height, data.Result.Events, true
	case types.EventDataNewBlockEvents:
		height, events = data.Height, data.Events
	case types.EventDataNewBlock:
		height, events = data.Block.Height, data.ResultFinalizeBlock.Events
	default:
		t.Fatalf("unexpected regular event data %T", data)
	}
	positions := make(map[string]uint32)
	rows := make(map[string][]slimTestRow)
	for _, ev := range events {
		phase := "end_block"
		if tx {
			phase = "tx"
		} else if n := len(ev.Attributes); n > 0 && ev.Attributes[n-1].Key == "mode" && ev.Attributes[n-1].Value == "BeginBlock" {
			phase = "begin_block"
		}
		index := positions[phase]
		positions[phase]++
		for _, pred := range predicates {
			if ev.Type != pred.eventType || !slices.Contains(regular.Events["tm.event"], pred.kind) {
				continue
			}
			if slices.ContainsFunc(ev.Attributes, func(attr abci.EventAttribute) bool {
				return attr.Key == pred.key && attr.Value == pred.value
			}) {
				id := slices.IndexFunc(ev.Attributes, func(attr abci.EventAttribute) bool { return attr.Key == "row" })
				require.NotEqual(t, -1, id)
				rows[phase] = append(rows[phase], slimTestRow{phase, index, ev.Attributes[id].Value})
				break
			}
		}
	}
	return height, slices.Concat(rows["begin_block"], rows["tx"], rows["end_block"])
}

func TestSlimSubscriptionRejectsLossyQueries(t *testing.T) {
	const tx = "tm.event='Tx' AND "
	const block = "tm.event='NewBlockEvents' AND "
	event := func(typ, key, value string) abci.Event {
		return abci.Event{Type: typ, Attributes: []abci.EventAttribute{{Key: key, Value: value}}}
	}
	for _, tc := range []struct {
		query, reason string
		events        []abci.Event
		publications  []string
	}{
		{tx + "trade.a='1' AND trade.b='2'", "second attribute predicate",
			[]abci.Event{event("trade", "a", "1"), event("trade", "b", "2")}, []string{types.EventTx}},
		{block + "trade.mode='BeginBlock'", "block phase marker",
			[]abci.Event{event("trade", "mode", "BeginBlock")}, []string{types.EventNewBlockEvents}},
		{tx + "trade.order.id='42'", "ambiguous tag",
			[]abci.Event{event("trade", "order.id", "42")}, []string{types.EventTx}},
		{"trade.a='1'", "requires tm.event",
			[]abci.Event{event("trade", "a", "1")}, []string{types.EventNewBlock, types.EventNewBlockEvents}},
		{tx + "trade.a EXISTS", "nonempty quoted string",
			[]abci.Event{event("trade.a", "other", "1")}, []string{types.EventTx}},
		{tx + "trade.a=''", "nonempty quoted string",
			[]abci.Event{event("trade.a", "other", "1")}, []string{types.EventTx}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			env, conn := newSlimTestRPC(t)
			_, err := env.Subscribe(conn.request(1), &tc.query, nil, true)
			require.ErrorContains(t, err, tc.reason)
			_, err = env.Subscribe(conn.request(2), &tc.query, nil, false)
			require.NoError(t, err)
			for i, publication := range tc.publications {
				publishSlimTestEvents(t, env.EventBus, publication, int64(i+1), tc.events)
				response := conn.read(t)
				require.Equal(t, rpctypes.JSONRPCIntID(2), response.ID)
				var regular ctypes.ResultEvent
				require.NoError(t, cmtjson.Unmarshal(response.Result, &regular))
				require.Contains(t, regular.Events["tm.event"], publication)
			}
		})
	}
}

func publishSlimTestEvents(t *testing.T, bus *types.EventBus, kind string, height int64, events []abci.Event) {
	t.Helper()
	switch kind {
	case types.EventTx:
		require.NoError(t, bus.PublishEventTx(types.EventDataTx{TxResult: abci.TxResult{
			Height: height, Tx: []byte("test"), Result: abci.ExecTxResult{Events: events},
		}}))
	case types.EventNewBlock:
		require.NoError(t, bus.PublishEventNewBlock(types.EventDataNewBlock{
			Block:               &types.Block{Header: types.Header{Height: height}},
			ResultFinalizeBlock: abci.ResponseFinalizeBlock{Events: events},
		}))
	case types.EventNewBlockEvents:
		require.NoError(t, bus.PublishEventNewBlockEvents(types.EventDataNewBlockEvents{Height: height, Events: events}))
	default:
		t.Fatalf("unexpected publication %s", kind)
	}
}

type slimTestConn struct {
	ctx       context.Context
	responses chan rpctypes.RPCResponse
}

func newSlimTestRPC(t *testing.T) (*Environment, *slimTestConn) {
	t.Helper()
	bus := types.NewEventBus()
	require.NoError(t, bus.Start())
	t.Cleanup(func() { require.NoError(t, bus.Stop()) })
	return &Environment{EventBus: bus, Config: *cfg.DefaultRPCConfig(), Logger: log.NewNopLogger()},
		&slimTestConn{ctx: t.Context(), responses: make(chan rpctypes.RPCResponse, 16)}
}

func (c *slimTestConn) request(id int) *rpctypes.Context {
	return &rpctypes.Context{JSONReq: &rpctypes.RPCRequest{ID: rpctypes.JSONRPCIntID(id)}, WSConn: c}
}

func (c *slimTestConn) read(t *testing.T) rpctypes.RPCResponse {
	t.Helper()
	select {
	case response := <-c.responses:
		require.Nil(t, response.Error)
		return response
	case <-time.After(3 * time.Second):
		t.Fatal("subscription did not deliver its next frame")
		return rpctypes.RPCResponse{}
	}
}

func (c *slimTestConn) Context() context.Context { return c.ctx }
func (*slimTestConn) GetRemoteAddr() string      { return "slim-test" }
func (c *slimTestConn) TryWriteRPCResponse(response rpctypes.RPCResponse) bool {
	select {
	case c.responses <- response:
		return true
	default:
		return false
	}
}

func (c *slimTestConn) WriteRPCResponse(ctx context.Context, response rpctypes.RPCResponse) error {
	select {
	case c.responses <- response:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
