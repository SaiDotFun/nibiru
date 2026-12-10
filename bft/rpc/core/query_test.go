package core

import (
	"strings"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	txkv "github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
)

func TestSubscriptionQueryLengthRoundTrip(t *testing.T) {
	compact := "a='" + strings.Repeat("x", maxQueryLength-4) + "'"
	require.Len(t, compact, maxQueryLength)
	_, err := subscriptionQuery(&compact, nil)
	require.ErrorContains(t, err, "maximum canonical query length exceeded")
	compact = "a='" + strings.Repeat("x", maxQueryLength-6) + "'"
	query, err := subscriptionQuery(&compact, nil)
	require.NoError(t, err)
	key := query.String()
	require.Len(t, key, maxQueryLength)
	again, err := subscriptionQuery(&key, nil)
	require.NoError(t, err)
	require.Equal(t, key, again.String())
}

func TestSearchRejectsOR(t *testing.T) {
	env := &Environment{
		TxIndexer:    txkv.NewTxIndex(dbm.NewMemDB()),
		BlockIndexer: blockkv.New(dbm.NewMemDB()),
	}
	ctx := &rpctypes.Context{}
	input := "a.x = '1' OR b.y = '2'"
	_, err := env.TxSearch(ctx, input, false, nil, nil, "")
	require.ErrorIs(t, err, cmtquery.ErrUnsupportedOR)
	_, err = env.BlockSearch(ctx, input, nil, nil, "")
	require.ErrorIs(t, err, cmtquery.ErrUnsupportedOR)
}
