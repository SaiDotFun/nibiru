package main

import (
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// A node indexes each block with AddBatch, where the latest inclusion of a
// transaction wins even if it failed. Only TxIndex.Index, which no node path
// calls, keeps an earlier success.
func TestLatestInclusionWinsInNodeIndexing(t *testing.T) {
	tx := types.Tx("same bytes")
	inclusion := func(height int64, code uint32) *abci.TxResult {
		return &abci.TxResult{Height: height, Tx: tx, Result: abci.ExecTxResult{Code: code}}
	}
	for _, codes := range [][2]uint32{{0, 5}, {5, 0}, {0, 0}, {5, 5}} {
		idx := kv.NewTxIndex(dbm.NewMemDB())
		for i, code := range codes {
			require.NoError(t, idx.AddBatch(&txindex.Batch{Ops: []*abci.TxResult{inclusion(int64(i+1), code)}}))
		}
		got, err := idx.Get(tx.Hash())
		require.NoError(t, err)
		require.Equal(t, int64(2), got.Height, "codes %v", codes)
	}

	idx := kv.NewTxIndex(dbm.NewMemDB())
	require.NoError(t, idx.Index(inclusion(1, 0)))
	require.NoError(t, idx.Index(inclusion(2, 5)))
	got, err := idx.Get(tx.Hash())
	require.NoError(t, err)
	require.Equal(t, int64(1), got.Height)
}
