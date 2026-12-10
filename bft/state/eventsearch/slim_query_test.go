package eventsearch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
)

func TestCompileLiveFilter(t *testing.T) {
	const tx = "tm.event='Tx' AND "
	const block = "tm.event='NewBlockEvents' AND "
	for _, tc := range []struct {
		query string
		want  string
	}{
		{
			block + "(fill.trader='alice' OR cancel.trader='alice')",
			`{"any":[
			{"type":"fill","phases":["begin_block","end_block"],"attributes":[{"key":"trader","eq":"alice"}]},
			{"type":"cancel","phases":["begin_block","end_block"],"attributes":[{"key":"trader","eq":"alice"}]}
			]}`,
		},
		{
			"(" + tx + "request.id='1') OR (" + block + "ack.id='1')",
			`{"any":[
			{"type":"request","phases":["tx"],"attributes":[{"key":"id","eq":"1"}]},
			{"type":"ack","phases":["begin_block","end_block"],"attributes":[{"key":"id","eq":"1"}]}
			]}`,
		},
		{
			tx + "(" + strings.Repeat("x.a='1' OR ", 15) + "x.b='2')",
			`{"any":[` + strings.Repeat(`{"type":"x","phases":["tx"],"attributes":[{"key":"a","eq":"1"}]},`, 15) +
				`{"type":"x","phases":["tx"],"attributes":[{"key":"b","eq":"2"}]}]}`,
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
		{tx + "tx.height=2", "tx.height = 2"},
		{block + "block.height EXISTS", "block.height EXISTS"},
		{tx + "tx.hash='AB'", "tx.hash = 'AB'"},
		{tx + "wasm.x > 3", "wasm.x > 3"},
		{tx + "wasm.x < 4", "wasm.x < 4"},
		{tx + "wasm.x CONTAINS 'a'", "wasm.x CONTAINS 'a'"},
		{tx + "wasm.x=1", "wasm.x = 1"},
		{tx + "wasm.x=DATE 2026-12-10", "wasm.x = DATE 2026-12-10"},
		{tx + "wasm.x=TIME 2026-12-10T00:00:00Z", "wasm.x = TIME 2026-12-10T00:00:00Z"},
		{tx + "wasm EXISTS", "wasm EXISTS requires an event type and attribute"},
		{tx + "trade.a='1' AND trade.b='2'", "trade.b = '2' adds a second attribute predicate"},
		{tx + "fill.trader='alice' AND cancel.trader='alice'", "cancel.trader = 'alice' adds a second attribute predicate"},
		{block + "trade.mode='BeginBlock'", "trade.mode = 'BeginBlock' can match a block phase marker"},
		{tx + "trade.mode='BeginBlock'", "trade.mode = 'BeginBlock' can match a block phase marker"},
		{tx + "trade.order.id='42'", "trade.order.id = '42' has an ambiguous tag"},
		{"trade.a='1'", "requires tm.event = 'Tx' or 'NewBlockEvents'"},
		{tx + "trade.a='1' OR trade.b='2'", "requires tm.event = 'Tx' or 'NewBlockEvents'"},
		{tx + "trade.a EXISTS", "trade.a EXISTS requires equality to a nonempty quoted string"},
		{tx + "trade.a=''", "trade.a = '' requires equality to a nonempty quoted string"},
		{"tm.event='NewBlockHeader' AND fill.trader='alice'", "tm.event = 'NewBlockHeader'"},
		{"tm.event EXISTS AND fill.trader='alice'", "tm.event EXISTS requires equality"},
		{"tm.event='Tx' AND tm.event='NewBlockEvents' AND fill.trader='alice'", "tm.event = 'NewBlockEvents' conflicts"},
		{"tm.event='Tx'", "requires an event attribute"},
		{"tm.event='NewBlockEvents'", "requires an event attribute"},
		{strings.Repeat("x.a='1' OR ", 16) + "x.a='1'", "at most 16 branches"},
		{strings.Repeat("(x.a='1' OR x.b='2') AND ", 4) + "(x.a='1' OR x.b='2')", "at most 16 branches"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := syntax.ParseSubscription(tc.query)
			require.NoError(t, err)
			_, err = CompileLiveFilter(expr)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
