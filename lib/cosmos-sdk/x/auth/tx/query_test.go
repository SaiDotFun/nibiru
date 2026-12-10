package tx

import (
	"testing"

	"github.com/stretchr/testify/require"

	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
)

func TestQueryTxsByEventsRejectsORBeforeCallingNode(t *testing.T) {
	node := new(txSearchStub)
	ctx := client.Context{}.WithClient(node)
	events := []string{"tx.height = 7", "(a.x = '1' OR b.y = '2')"}
	_, err := QueryTxsByEvents(ctx, events, 1, 1, "")
	require.ErrorIs(t, err, cmtquery.ErrUnsupportedOR)
	require.Empty(t, node.queries)

	events[1] = "(a.x = '1 OR 2' AND OR EXISTS)"
	_, err = QueryTxsByEvents(ctx, events, 1, 1, "")
	require.NoError(t, err)
	require.Equal(t, []string{"tx.height = 7 AND (a.x = '1 OR 2' AND OR EXISTS)"}, node.queries)
}
