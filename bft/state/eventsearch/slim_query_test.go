package eventsearch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
)

func TestCompileLiveFilter(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  string
	}{
		{
			"wasm.v1.trader='alice' AND wasm.v1.amount EXISTS",
			`{"any":[{"type":"wasm.v1","attributes":[{"key":"trader","eq":"alice"},{"key":"amount","exists":true}]}]}`,
		},
		{
			"tm.event='NewBlockEvents' AND (fill.trader='alice' OR cancel.trader='alice')",
			`{"any":[
			{"type":"fill","phases":["begin_block","end_block"],"attributes":[{"key":"trader","eq":"alice"}]},
			{"type":"cancel","phases":["begin_block","end_block"],"attributes":[{"key":"trader","eq":"alice"}]}
			]}`,
		},
		{
			"(trade.a='' OR trade.b EXISTS) AND (trade.c='1' OR trade.d EXISTS)",
			`{"any":[
			{"type":"trade","attributes":[{"key":"a","eq":""},{"key":"c","eq":"1"}]},
			{"type":"trade","attributes":[{"key":"a","eq":""},{"key":"d","exists":true}]},
			{"type":"trade","attributes":[{"key":"b","exists":true},{"key":"c","eq":"1"}]},
			{"type":"trade","attributes":[{"key":"b","exists":true},{"key":"d","exists":true}]}
			]}`,
		},
		{
			"(tm.event='Tx' AND request.id EXISTS) OR ack.id EXISTS",
			`{"any":[
			{"type":"request","phases":["tx"],"attributes":[{"key":"id","exists":true}]},
			{"type":"ack","attributes":[{"key":"id","exists":true}]}
			]}`,
		},
		{
			strings.Repeat("x.a EXISTS OR ", 15) + "x.b EXISTS",
			`{"any":[` + strings.Repeat(`{"type":"x","attributes":[{"key":"a","exists":true}]},`, 15) +
				`{"type":"x","attributes":[{"key":"b","exists":true}]}]}`,
		},
	} {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := syntax.ParseSubscription(tc.query)
			require.NoError(t, err)
			filter, err := CompileLiveFilter(expr)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, strings.TrimPrefix(filter.String(), "filter:"))
		})
	}

	for _, tc := range []struct {
		query string
		want  string
	}{
		{"tx.height=2", "tx.height = 2"},
		{"block.height EXISTS", "block.height EXISTS"},
		{"tx.hash='AB'", "tx.hash = 'AB'"},
		{"wasm.x > 3", "wasm.x > 3"},
		{"wasm.x < 4", "wasm.x < 4"},
		{"wasm.x CONTAINS 'a'", "wasm.x CONTAINS 'a'"},
		{"wasm.x=1", "wasm.x = 1"},
		{"wasm.x=DATE 2026-12-10", "wasm.x = DATE 2026-12-10"},
		{"wasm.x=TIME 2026-12-10T00:00:00Z", "wasm.x = TIME 2026-12-10T00:00:00Z"},
		{"wasm EXISTS", "wasm EXISTS requires an event type and attribute"},
		{"fill.trader='alice' AND cancel.trader='alice'", "cancel.trader = 'alice' spans event types"},
		{"tm.event='NewBlockHeader' AND fill.trader EXISTS", "tm.event = 'NewBlockHeader'"},
		{"tm.event EXISTS AND fill.trader EXISTS", "tm.event EXISTS requires equality"},
		{"tm.event='Tx' AND tm.event='NewBlockEvents' AND fill.trader EXISTS", "tm.event = 'NewBlockEvents' conflicts"},
		{"tm.event='Tx'", "requires an event attribute"},
		{"tm.event='NewBlockEvents'", "requires an event attribute"},
		{strings.Repeat("x.a EXISTS OR ", 16) + "x.a EXISTS", "at most 16 branches"},
		{strings.Repeat("(x.a EXISTS OR x.b EXISTS) AND ", 4) + "(x.a EXISTS OR x.b EXISTS)", "at most 16 branches"},
		{strings.Repeat("x.a EXISTS AND ", 16) + "x.b EXISTS", "x.b EXISTS exceeds the limit of 16 attributes"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := syntax.ParseSubscription(tc.query)
			require.NoError(t, err)
			_, err = CompileLiveFilter(expr)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
