package jsonrpc

import (
	"context"
	"errors"
	"math/big"
	"testing"

	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmrpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
)

var errNoResults = errors.New("no results for this block")

// logRangeNode has the head block 3. It has no results for later blocks and for
// block "missing".
type logRangeNode struct {
	*filterReadNode
	missing int64
}

func (n logRangeNode) BlockResults(ctx context.Context, height *int64) (*tmrpctypes.ResultBlockResults, error) {
	if *height > 3 || *height == n.missing {
		return nil, errNoResults
	}
	return n.filterReadNode.BlockResults(ctx, height)
}

func logRangeAPI(t *testing.T, missing int64) *FiltersAPI {
	node := logRangeNode{&filterReadNode{t: t, ctx: t.Context()}, missing}
	return &FiltersAPI{
		logger: log.NewNopLogger(),
		backend: &Backend{
			ctx:         context.Background(),
			clientCtx:   client.Context{Client: node},
			queryClient: &rpc.QueryClient{QueryClient: node},
			cfg:         *config.DefaultConfig(),
		},
		filters: make(map[gethrpc.ID]*filter),
	}
}

// A range that ends after the head block returns the logs up to the head.
func TestGetLogsPastHead(t *testing.T) {
	const head = 3
	for _, to := range []int64{head, head + 1, head + 50} {
		logs, err := logRangeAPI(t, 0).GetLogs(t.Context(),
			filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(to)})
		require.NoError(t, err)
		require.Len(t, logs, head, "to block %d", to)
	}
	logs, err := logRangeAPI(t, 0).GetLogs(t.Context(),
		filters.FilterCriteria{FromBlock: big.NewInt(4), ToBlock: big.NewInt(5)})
	require.NoError(t, err)
	require.Equal(t, []*gethcore.Log{}, logs)
}
