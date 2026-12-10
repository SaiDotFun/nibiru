package jsonrpc

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	tmrpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	grpctypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/grpc"
)

func TestGetLogsCancellation(t *testing.T) {
	ranged := filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2)}
	hash := common.Hash{1}
	single := filters.FilterCriteria{BlockHash: &hash}
	rangeReads := []string{"params", "block:3", "results:3", "results:1", "results:2"}
	hashReads := []string{"hash", "results:1"}
	for _, tc := range []struct {
		name     string
		criteria filters.FilterCriteria
		reads    []string
	}{
		{"range", ranged, rangeReads},
		{"hash", single, hashReads},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Cancel before any read and after each possible synchronous read.
			for count := 0; count <= len(tc.reads); count++ {
				t.Run(fmt.Sprintf("after_%d_reads", count), func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					node := &filterReadNode{t: t, ctx: ctx}
					if count == 0 {
						cancel()
					} else {
						node.cancel = cancel
						node.cancelOn = tc.reads[count-1]
					}

					api := node.filtersAPI()
					if count == 0 {
						filter := newFilter(api.logger, *api.backend, tc.criteria, nil)
						logs, err := filter.Logs(ctx, 10, 10)
						require.Equal(t, context.Canceled, err)
						require.Nil(t, logs)
					}
					logs, err := api.GetLogs(ctx, tc.criteria)
					require.Equal(t, context.Canceled, err)
					require.Nil(t, logs)
					require.Len(t, node.reads, count)
					if count > 0 {
						require.Equal(t, tc.reads[:count], node.reads)
					}
				})
			}
		})
	}
}

func TestGetFilterLogsCancellationRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	node := &filterReadNode{t: t, ctx: ctx, cancel: cancel, cancelOn: "results:2"}
	api := node.filtersAPI()
	id := gethrpc.ID("0x1")
	criteria := filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(2)}
	pending := []*gethcore.Log{{BlockNumber: 3}}
	installed := &filter{typ: filters.LogsSubscription, crit: criteria, logs: pending}
	api.filters[id] = installed

	logs, err := api.GetFilterLogs(ctx, id)
	require.Equal(t, context.Canceled, err)
	require.Nil(t, logs)
	require.Same(t, installed, api.filters[id])
	require.Equal(t, pending, installed.logs)
	require.Equal(t, criteria, installed.crit)

	reads := []string{"params", "block:3", "results:3", "results:1", "results:2"}
	require.Equal(t, reads, node.reads)
	node.ctx = t.Context()
	node.cancelOn = ""
	node.reads = nil
	logs, err = api.GetFilterLogs(node.ctx, id)
	require.NoError(t, err)
	require.Equal(t, reads, node.reads)
	require.Len(t, logs, 2)
	require.EqualValues(t, 1, logs[0].BlockNumber)
	require.EqualValues(t, 2, logs[1].BlockNumber)
	require.Equal(t, pending, installed.logs)

	direct, err := api.GetLogs(node.ctx, criteria)
	require.NoError(t, err)
	require.Equal(t, direct, logs)
}

type filterReadNode struct {
	cmtrpcclient.Client
	evm.QueryClient
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	cancelOn string
	reads    []string
}

func (n *filterReadNode) filtersAPI() *FiltersAPI {
	return &FiltersAPI{
		logger: log.NewNopLogger(),
		backend: &Backend{
			ctx:         context.Background(),
			clientCtx:   client.Context{Client: n},
			queryClient: &rpc.QueryClient{QueryClient: n},
			cfg:         *config.DefaultConfig(),
		},
		filters: make(map[gethrpc.ID]*filter),
	}
}

func (n *filterReadNode) read(ctx context.Context, name string) {
	n.t.Helper()
	require.True(n.t, ctx == n.ctx, "wrong context on %s", name)
	require.NoError(n.t, ctx.Err(), "read after cancellation: %s", name)
	n.reads = append(n.reads, name)
	if name == n.cancelOn {
		n.cancel()
	}
}

func (n *filterReadNode) Params(ctx context.Context, _ *evm.QueryParamsRequest, options ...grpc.CallOption) (*evm.QueryParamsResponse, error) {
	n.read(ctx, "params")
	for _, option := range options {
		if header, ok := option.(grpc.HeaderCallOption); ok {
			*header.HeaderAddr = metadata.Pairs(grpctypes.GRPCBlockHeightHeader, "3")
		}
	}
	return &evm.QueryParamsResponse{}, nil
}

func (n *filterReadNode) Block(ctx context.Context, height *int64) (*tmrpctypes.ResultBlock, error) {
	n.read(ctx, fmt.Sprintf("block:%d", *height))
	return &tmrpctypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: *height}}}, nil
}

func (n *filterReadNode) BlockByHash(ctx context.Context, hash []byte) (*tmrpctypes.ResultBlock, error) {
	n.read(ctx, "hash")
	require.Equal(n.t, (common.Hash{1}).Bytes(), hash)
	return &tmrpctypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: 1}}}, nil
}

func (n *filterReadNode) BlockResults(ctx context.Context, height *int64) (*tmrpctypes.ResultBlockResults, error) {
	n.read(ctx, fmt.Sprintf("results:%d", *height))
	event, err := sdk.TypedEventToEvent(&evm.EventTxLog{Logs: []evm.Log{evm.NewLogFromEth(&gethcore.Log{
		Address:     common.Address{1},
		BlockNumber: uint64(*height),
	})}})
	require.NoError(n.t, err)
	return &tmrpctypes.ResultBlockResults{
		Height:     *height,
		TxsResults: []*abci.ExecTxResult{{Events: []abci.Event{abci.Event(event)}}},
	}, nil
}
