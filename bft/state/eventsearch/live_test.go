package eventsearch

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestParseLiveFilter(t *testing.T) {
	first, err := ParseLiveFilter([]byte(`{"any":[{"type":"fill","attributes":[{"eq":"A","key":"trader"}],"type":"fill"}],"blocks":true}`))
	require.NoError(t, err)
	second, err := ParseLiveFilter([]byte(`{ "blocks": true, "any": [{"type":"fill","attributes":[{"key":"trader","eq":"A"}]}] }`))
	require.NoError(t, err)
	require.Equal(t, `filter:{"blocks":true,"any":[{"type":"fill","attributes":[{"key":"trader","eq":"A"}]}]}`, first.String())
	require.Equal(t, first.String(), second.String())
	for _, tc := range []struct{ raw, want string }{
		{`{}`, "requires blocks"},
		{`{"any":[{}]}`, "event type is required"},
		{`{"any":[null]}`, "expected an object"},
		{`{"any":[{"max_height":0}]}`, "height bounds"},
		{`{"any":[{"type":"fill","phases":["invalid"]}]}`, "unknown event phase"},
		{`{"any":[{"type":"fill","attributes":[{"key":"trader"}]}]}`, "requires exactly one"},
		{`{"any":[{"type":"fill","attributes":[` + strings.Repeat(`{"key":"a","exists":true},`, 16) + `{"key":"b","exists":true}]}]}`, "at most 16 attributes"},
	} {
		_, err := ParseLiveFilter([]byte(tc.raw))
		require.ErrorContains(t, err, tc.want)
	}
}

func TestLiveFilterPrefilters(t *testing.T) {
	trader := "A"
	entry := Filter{Type: "settlement.fill", Attributes: []AttributeFilter{{Key: "trader", Eq: &trader}}}
	for _, tc := range []struct {
		name    string
		filter  LiveFilter
		kind    string
		traders []string
		want    bool
	}{
		{"match", LiveFilter{Any: []Filter{entry}}, types.EventNewBlockEvents, []string{"B", "A"}, true},
		{"other trader", LiveFilter{Any: []Filter{entry}}, types.EventNewBlockEvents, []string{"B"}, false},
		{"other message", LiveFilter{Any: []Filter{entry}}, types.EventNewBlockHeader, []string{"A"}, false},
		{"no attributes", LiveFilter{Any: []Filter{{Type: entry.Type}}}, types.EventNewBlockEvents, nil, true},
		{"block tick", LiveFilter{Blocks: true}, types.EventNewBlockEvents, nil, true},
		{"tx phase excluded", LiveFilter{Any: []Filter{{Type: entry.Type, Phases: []string{PhaseEndBlock}}}}, types.EventTx, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := map[string][]string{types.EventTypeKey: {tc.kind}}
			if tc.traders != nil {
				events[entry.Type+".trader"] = tc.traders
			}
			matched, err := tc.filter.Matches(events)
			require.NoError(t, err)
			require.Equal(t, tc.want, matched)
		})
	}
}

func TestLiveFilterSelectGolden(t *testing.T) {
	filter := LiveFilter{Any: []Filter{
		{Type: "begin"}, {Type: "end"}, {Type: "end", Phases: []string{PhaseEndBlock}}, {Type: "bare"},
	}}
	block := types.EventDataNewBlockEvents{Height: 9, Events: []abci.Event{
		{Type: "unused", Attributes: []abci.EventAttribute{{Key: "mode", Value: "BeginBlock"}}},
		{Type: "end", Attributes: []abci.EventAttribute{{Key: "mode", Value: "EndBlock"}}},
		{Type: "", Attributes: []abci.EventAttribute{{Key: "mode", Value: "EndBlock"}}},
		{Type: "begin", Attributes: []abci.EventAttribute{
			{Key: "k", Value: "first"}, {Key: "k", Value: "second"}, {Key: "mode", Value: "BeginBlock"},
		}},
		{Type: "end", Attributes: []abci.EventAttribute{{Key: "mode", Value: "ordinary"}}},
		{Type: "bare"},
	}}
	require.Equal(t, []ObjectEvent{
		{Height: 9, Phase: PhaseBeginBlock, EventIndex: 1, Event: map[string]OrderedAttributes{"begin": {{Key: "k", Value: "first"}}}},
		{Height: 9, Phase: PhaseEndBlock, EventIndex: 0, Event: map[string]OrderedAttributes{"end": {}}},
		{Height: 9, Phase: PhaseEndBlock, EventIndex: 2, Event: map[string]OrderedAttributes{"end": {{Key: "mode", Value: "ordinary"}}}},
		{Height: 9, Phase: PhaseEndBlock, EventIndex: 3, Event: map[string]OrderedAttributes{"bare": {}}},
	}, filter.Select(block))
}

func TestLiveFilterUnmatchedTransactionSkipsHash(t *testing.T) {
	tx := types.EventDataTx{TxResult: abci.TxResult{
		Tx: []byte("unrelated transaction"), Result: abci.ExecTxResult{Events: []abci.Event{{Type: "other"}}},
	}}
	filter := LiveFilter{Any: []Filter{{Type: "fill"}}}
	require.Empty(t, filter.Select(tx))
	require.Zero(t, testing.AllocsPerRun(10, func() { filter.Select(tx) }))
}
