package jsonrpc

import (
	"context"
	"math"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmbytes "github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	tmtypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	grpctypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/grpc"
)

func TestFeeHistoryRejectsInvalidPercentiles(t *testing.T) {
	backend := &Backend{}
	for _, tc := range []struct {
		name        string
		percentiles []float64
		wantError   string
	}{
		{"count", make([]float64, 101), "at most 100 reward percentiles"},
		{"duplicate", []float64{10, 10}, "strictly increasing"},
		{"out of order", []float64{90, 10}, "strictly increasing"},
		{"out of range", []float64{101}, "between 0 and 100"},
		{"not a number", []float64{math.NaN()}, "between 0 and 100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := backend.FeeHistory(1, 1, tc.percentiles)
			require.ErrorContains(t, err, tc.wantError)
		})
	}

	_, err := backend.FeeHistory(math.MaxUint64, 1, nil)
	require.ErrorContains(t, err, "user block count")
	res, err := backend.FeeHistory(0, math.MaxInt64, []float64{0, 100})
	require.NoError(t, err)
	require.Empty(t, res.GasUsedRatio)
}

func TestGetProofRequestLimit(t *testing.T) {
	backend := &Backend{}
	_, err := backend.getProof(context.Background(), common.Address{}, make([]string, maxGetProofKeys+1), rpc.BlockNumberOrHash{})
	require.ErrorContains(t, err, "too many storage keys requested")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = backend.getProof(ctx, common.Address{}, make([]string, maxGetProofKeys), rpc.BlockNumberOrHash{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestGetProofCancelsABCIQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node := &proofQueryNode{cancel: cancel}
	clientCtx := client.Context{Client: node}
	backend := &Backend{clientCtx: clientCtx, queryClient: rpc.NewQueryClient(clientCtx)}
	height := rpc.BlockNumber(10)
	_, err := backend.getProof(ctx, common.Address{}, []string{"0x1", "0x2"}, rpc.BlockNumberOrHash{BlockNumber: &height})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, node.proofQueries)
	require.True(t, node.sawCanceledContext)
}

type proofQueryNode struct {
	client.TendermintRPC
	cancel             context.CancelFunc
	proofQueries       int
	sawCanceledContext bool
}

func (n *proofQueryNode) Block(_ context.Context, height *int64) (*tmtypes.ResultBlock, error) {
	return &tmtypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: *height}}}, nil
}

func (n *proofQueryNode) ABCIQueryWithOptions(ctx context.Context, _ string, _ tmbytes.HexBytes, _ cmtrpcclient.ABCIQueryOptions) (*tmtypes.ResultABCIQuery, error) {
	n.proofQueries++
	n.cancel()
	n.sawCanceledContext = ctx.Err() == context.Canceled
	// An in-process CometBFT query can finish after request cancellation.
	return &tmtypes.ResultABCIQuery{}, nil
}

func TestGetLatestProofKeepsResolvedHeight(t *testing.T) {
	node := &advancingProofNode{latestHeight: 10}
	api := NewImplEthAPI(log.NewNopLogger(), &Backend{
		clientCtx:   client.Context{Client: node},
		queryClient: &rpc.QueryClient{QueryClient: node},
	})

	latest := rpc.EthLatestBlockNumber
	result, err := api.GetProof(t.Context(), common.Address{}, []string{"0x1"}, rpc.BlockNumberOrHash{BlockNumber: &latest})

	require.NoError(t, err)
	require.Len(t, result.StorageProof, 1)
	require.EqualValues(t, 11, node.latestHeight)
	require.Equal(t, 1, node.paramsQueries)
	require.Equal(t, []string{"10"}, node.accountHeight)
	require.Equal(t, []int64{10, 10}, node.proofHeights)
}

type advancingProofNode struct {
	client.TendermintRPC
	evm.QueryClient
	latestHeight  int64
	paramsQueries int
	accountHeight []string
	proofHeights  []int64
}

func (n *advancingProofNode) Params(_ context.Context, _ *evm.QueryParamsRequest, options ...grpc.CallOption) (*evm.QueryParamsResponse, error) {
	n.paramsQueries++
	for _, option := range options {
		if header, ok := option.(grpc.HeaderCallOption); ok {
			*header.HeaderAddr = metadata.Pairs(grpctypes.GRPCBlockHeightHeader, strconv.FormatInt(n.latestHeight, 10))
		}
	}
	return &evm.QueryParamsResponse{}, nil
}

func (n *advancingProofNode) Block(_ context.Context, height *int64) (*tmtypes.ResultBlock, error) {
	// The app commits another block after the query resolves "latest".
	n.latestHeight++
	return &tmtypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: *height}}}, nil
}

func (n *advancingProofNode) EthAccount(ctx context.Context, _ *evm.QueryEthAccountRequest, _ ...grpc.CallOption) (*evm.QueryEthAccountResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	n.accountHeight = md.Get(grpctypes.GRPCBlockHeightHeader)
	return &evm.QueryEthAccountResponse{BalanceWei: "0"}, nil
}

func (n *advancingProofNode) ABCIQueryWithOptions(_ context.Context, _ string, _ tmbytes.HexBytes, opts cmtrpcclient.ABCIQueryOptions) (*tmtypes.ResultABCIQuery, error) {
	n.proofHeights = append(n.proofHeights, opts.Height)
	return &tmtypes.ResultABCIQuery{Response: abci.ResponseQuery{Height: opts.Height}}, nil
}
