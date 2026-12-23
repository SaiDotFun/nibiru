package core

import (
	"strings"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	txkv "github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
)

func TestSubscriptionQueryLengthRoundTrip(t *testing.T) {
	compact := "a='" + strings.Repeat("x", maxQueryLength-4) + "'"
	require.Len(t, compact, maxQueryLength)
	query, err := subscriptionQuery(&compact, nil, false, false)
	require.NoError(t, err)
	key := query.String()
	require.Len(t, key, maxQueryLength+2)
	_, err = subscriptionQuery(&key, nil, false, false)
	require.ErrorContains(t, err, "maximum query length exceeded")
	for _, input := range []string{compact, key} {
		again, err := subscriptionQuery(&input, nil, false, true)
		require.NoError(t, err)
		require.Equal(t, key, again.String())
	}
	_, err = ParseUnsubscribeQuery(" " + key)
	require.ErrorContains(t, err, "maximum query length exceeded")
	_, err = ParseUnsubscribeQuery("a = '" + strings.Repeat("x", maxUnsubscribeQueryLength) + "'")
	require.ErrorContains(t, err, "maximum query length exceeded")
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

func TestSubscriptionPreservesLegacyFlatConjunctions(t *testing.T) {
	query := strings.Repeat("a=1AND ", 72) + "a=1"
	parsed, err := ParseSubscriptionQuery(query)
	require.NoError(t, err)
	require.Greater(t, len(parsed.String()), maxQueryLength)
	again, err := ParseUnsubscribeQuery(parsed.String())
	require.NoError(t, err)
	require.Equal(t, parsed.String(), again.String())
	for _, input := range []string{"(" + query + ")", strings.Replace(query, "AND", "OR", 1)} {
		_, err = ParseSubscriptionQuery(input)
		require.ErrorIs(t, err, syntax.ErrConditionCount)
	}
}
