package core

import (
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	txkv "github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
)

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
