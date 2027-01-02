package jsonrpc

import (
	"testing"

	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

// Like go-ethereum, a request for no blocks gets an answer without entries.
func TestFeeHistoryOfNoBlocks(t *testing.T) {
	result, err := logRangeAPI(t, 0).backend.FeeHistory(0, gethrpc.LatestBlockNumber, []float64{50})
	require.NoError(t, err)
	require.Zero(t, result.OldestBlock.ToInt().Sign())
	require.Empty(t, result.BaseFee)
	require.Empty(t, result.Reward)
}
