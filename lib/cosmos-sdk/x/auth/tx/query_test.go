package tx

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
)

func TestQueryTxsByEventsRejectsORBeforeCallingNode(t *testing.T) {
	node := new(txSearchStub)
	ctx := client.Context{}.WithClient(node)
	events := []string{"tx.height = 7", "(a.x = '1' OR 'unterminated)"}
	_, err := QueryTxsByEvents(ctx, events, 1, 1, "")
	require.ErrorIs(t, err, cmtquery.ErrUnsupportedOR)
	require.Empty(t, node.queries)

	events[1] = "(a.x = '1 OR 2' AND OR EXISTS)"
	_, err = QueryTxsByEvents(ctx, events, 1, 1, "")
	require.NoError(t, err)
	require.Equal(t, []string{"tx.height = 7 AND (a.x = '1 OR 2' AND OR EXISTS)"}, node.queries)
}

func TestQueryTxsByEventsBoundsJoinedPredicates(t *testing.T) {
	node := new(txSearchStub)
	ctx := client.Context{}.WithClient(node)
	for _, test := range []struct {
		events []string
		err    string
	}{
		{[]string{strings.Repeat("!", 513)}, "maximum query length exceeded"},
		{[]string{"!", "a='" + strings.Repeat("x", 503) + "'"}, "maximum query length exceeded"},
		{slices.Repeat([]string{"a=1"}, 33), "maximum query condition count exceeded"},
		{[]string{strings.Repeat("a=1 AND ", 16) + "a=1", strings.Repeat("b=2 AND ", 15) + "b=2"}, "maximum query condition count exceeded"},
	} {
		_, err := QueryTxsByEvents(ctx, test.events, 1, 1, "")
		require.ErrorContains(t, err, test.err)
	}
	require.Empty(t, node.queries)
}
