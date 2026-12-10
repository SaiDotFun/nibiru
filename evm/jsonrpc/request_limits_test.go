package jsonrpc

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmbytes "github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/client/local"
	tmtypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	grpctypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/grpc"
)

func TestSimulationBatchPreservesIDsAndPinnedHeight(t *testing.T) {
	node := &callQueryNode{}
	conf := config.DefaultConfig()
	api := NewImplEthAPI(log.NewNopLogger(), &Backend{
		ctx:         t.Context(),
		clientCtx:   client.Context{Client: node},
		queryClient: &rpc.QueryClient{QueryClient: node},
		cfg:         *conf,
		chainID:     big.NewInt(1),
	})
	server := gethrpc.NewServer()
	t.Cleanup(server.Stop)
	require.NoError(t, server.RegisterName("eth", api))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`[
		{"jsonrpc":"2.0","id":"caller-id","method":"eth_call","params":[{},"0xa"]},
		{"jsonrpc":"2.0","id":9007199254740993,"method":"eth_call","params":[{},"0xb"]},
		{"jsonrpc":"2.0","method":"eth_call","params":[{},"0xa"]},
		{"jsonrpc":"2.0","id":"estimate","method":"eth_estimateGas","params":[{},"0xa"]},
		{"jsonrpc":"2.0","id":12,"method":"eth_estimateGas","params":[{},"0xb"]},
		{"jsonrpc":"2.0","id":"grpc-error","method":"eth_estimateGas","params":[{},"0xc"]},
		{"jsonrpc":"2.0","id":"height","method":"eth_blockNumber","params":[]}
	]`))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code)
	require.Contains(t, res.Body.String(), `"id":9007199254740993`)
	require.JSONEq(t, `[
		{"jsonrpc":"2.0","id":"caller-id","error":{"code":-32005,"message":"query capacity exhausted","data":{"reason":"rpc_overloaded"}}},
		{"jsonrpc":"2.0","id":9007199254740993,"result":"0x2a"},
		{"jsonrpc":"2.0","id":"estimate","error":{"code":-32005,"message":"query capacity exhausted","data":{"reason":"rpc_overloaded"}}},
		{"jsonrpc":"2.0","id":12,"result":"0x5208"},
		{"jsonrpc":"2.0","id":"grpc-error","error":{"code":-32000,"message":"rpc error: code = ResourceExhausted desc = query capacity exhausted"}},
		{"jsonrpc":"2.0","id":"height","result":"0xb"}
	]`, res.Body.String())
	require.Equal(t, []string{"10", "11", "10", "10", "11", "12"}, node.heights)
	require.Equal(t, []bool{true, true, true, false, false, false}, node.blockDeadlines)
}

type callQueryNode struct {
	*local.Local
	evm.QueryClient
	heights        []string
	blockDeadlines []bool
	onBlock        func(context.Context, int64)
	onEstimate     func(context.Context)
}

func (n *callQueryNode) Block(ctx context.Context, height *int64) (*tmtypes.ResultBlock, error) {
	deadline, ok := ctx.Deadline()
	n.blockDeadlines = append(n.blockDeadlines, ok && time.Until(deadline) > 0)
	if n.onBlock != nil {
		n.onBlock(ctx, *height)
	}
	return &tmtypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: *height}}}, nil
}

func (n *callQueryNode) EthCall(ctx context.Context, _ *evm.EthCallRequest, _ ...grpc.CallOption) (*evm.MsgEthereumTxResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	height := md.Get(grpctypes.GRPCBlockHeightHeader)[0]
	n.heights = append(n.heights, height)
	if height == "10" {
		return nil, sdkerrors.QueryCapacityError()
	}
	return &evm.MsgEthereumTxResponse{Ret: []byte{0x2a}}, nil
}

func (n *callQueryNode) Params(_ context.Context, _ *evm.QueryParamsRequest, opts ...grpc.CallOption) (*evm.QueryParamsResponse, error) {
	for _, opt := range opts {
		if header, ok := opt.(grpc.HeaderCallOption); ok {
			*header.HeaderAddr = metadata.Pairs(grpctypes.GRPCBlockHeightHeader, "11")
		}
	}
	return &evm.QueryParamsResponse{}, nil
}

func (n *callQueryNode) BlockResults(_ context.Context, _ *int64) (*tmtypes.ResultBlockResults, error) {
	return &tmtypes.ResultBlockResults{}, nil
}

func (n *callQueryNode) ABCIQueryWithOptions(context.Context, string, tmbytes.HexBytes, cmtrpcclient.ABCIQueryOptions) (*tmtypes.ResultABCIQuery, error) {
	return &tmtypes.ResultABCIQuery{}, nil
}

func (n *callQueryNode) EstimateGas(ctx context.Context, _ *evm.EthCallRequest, _ ...grpc.CallOption) (*evm.EstimateGasResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	height := strings.Join(md.Get(grpctypes.GRPCBlockHeightHeader), ",")
	n.heights = append(n.heights, height)
	if n.onEstimate != nil {
		n.onEstimate(ctx)
	}
	switch height {
	case "10":
		return nil, sdkerrors.QueryCapacityError()
	case "12":
		return nil, status.Error(codes.ResourceExhausted, sdkerrors.ErrQueryCapacity.Error())
	default:
		return &evm.EstimateGasResponse{Gas: 21_000}, nil
	}
}

func TestEstimateGasPreservesBlockSelectorMetadata(t *testing.T) {
	node := &callQueryNode{}
	backend := &Backend{
		clientCtx:   client.Context{Client: node},
		queryClient: &rpc.QueryClient{QueryClient: node},
		cfg:         *config.DefaultConfig(),
		chainID:     big.NewInt(1),
	}
	pending, latest, earliest, explicit := rpc.EthPendingBlockNumber, rpc.EthLatestBlockNumber, rpc.EthEarliestBlockNumber, rpc.BlockNumber(7)
	for _, tc := range []struct {
		name         string
		selector     *rpc.BlockNumber
		headerHeight int64
		queryHeight  []string
	}{
		{"default", nil, 11, nil},
		{"pending", &pending, 11, nil},
		{"latest", &latest, 11, nil},
		{"earliest", &earliest, 1, []string{"1"}},
		{"explicit", &explicit, 7, []string{"7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			node.onBlock = func(headerCtx context.Context, height int64) {
				require.True(t, headerCtx == ctx)
				require.Equal(t, tc.headerHeight, height)
			}
			node.onEstimate = func(queryCtx context.Context) {
				md, _ := metadata.FromOutgoingContext(queryCtx)
				require.Equal(t, tc.queryHeight, md.Get(grpctypes.GRPCBlockHeightHeader))
			}
			estimate, err := backend.EstimateGas(ctx, evm.JsonTxArgs{}, tc.selector)
			require.NoError(t, err)
			require.EqualValues(t, 21_000, estimate)
		})
	}
}

func TestEstimateAndFillUseCallerContext(t *testing.T) {
	node := &callQueryNode{}
	cfg := config.DefaultConfig()
	cfg.JSONRPC.EVMTimeout = time.Second
	api := NewImplEthAPI(log.NewNopLogger(), &Backend{
		ctx:         t.Context(),
		logger:      log.NewNopLogger(),
		clientCtx:   client.Context{Client: node},
		queryClient: &rpc.QueryClient{QueryClient: node},
		cfg:         *cfg,
		chainID:     big.NewInt(1),
	})
	to := common.HexToAddress("0x123456")
	fee := (*hexutil.Big)(big.NewInt(0))
	args := evm.JsonTxArgs{To: &to, MaxFeePerGas: fee, MaxPriorityFeePerGas: fee}
	filled, err := api.FillTransaction(t.Context(), args)
	require.NoError(t, err)
	require.EqualValues(t, 21_000, filled.Tx.Gas())
	require.Equal(t, []string{""}, node.heights)

	calls := []struct {
		name string
		call func(context.Context) error
	}{
		{"explicit estimate", func(ctx context.Context) error {
			latest := rpc.EthLatestBlockNumber
			_, err := api.EstimateGas(ctx, args, &latest)
			return err
		}},
		{"implicit estimate", func(ctx context.Context) error {
			_, err := api.FillTransaction(ctx, args)
			return err
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			node.onEstimate = func(queryCtx context.Context) {
				_, ok := queryCtx.Deadline()
				require.False(t, ok, "configured call timeout added an estimate deadline")
				md, _ := metadata.FromOutgoingContext(queryCtx)
				require.Empty(t, md.Get(grpctypes.GRPCBlockHeightHeader))
			}
			require.NoError(t, tc.call(t.Context()))

			wantDeadline := time.Now().Add(time.Minute)
			ctx, cancel := context.WithDeadline(t.Context(), wantDeadline)
			defer cancel()
			node.onEstimate = func(queryCtx context.Context) {
				deadline, ok := queryCtx.Deadline()
				require.True(t, ok)
				require.Equal(t, wantDeadline, deadline)
				md, _ := metadata.FromOutgoingContext(queryCtx)
				require.Empty(t, md.Get(grpctypes.GRPCBlockHeightHeader))
				cancel()
				require.ErrorIs(t, queryCtx.Err(), context.Canceled)
			}
			require.ErrorIs(t, tc.call(ctx), context.Canceled)
		})
	}
}

func TestWebSocketForwardingTimeout(t *testing.T) {
	requestCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the small request so the server can see a disconnected client.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			close(requestCanceled)
		case <-time.After(3 * time.Second):
			t.Error("forwarded request was not canceled")
		}
	}))
	t.Cleanup(upstream.Close)
	server := httptest.NewServer(&websocketsServer{
		rpcAddr:    strings.TrimPrefix(upstream.URL, "http://"),
		logger:     log.NewNopLogger(),
		lifecycle:  context.Background(),
		httpClient: &http.Client{Timeout: 250 * time.Millisecond},
	})
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"view","method":"eth_call","params":[{},"latest"]}`)))
	_, response, err := conn.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":"view","error":{"code":-32000,"message":"RPC forwarding timed out"}}`, string(response))
	select {
	case <-requestCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("forwarded request cancellation did not reach the server")
	}
}

func TestWebSocketForwardingErrorPreservesBatchIDs(t *testing.T) {
	response := forwardingError([]byte(`[
		{"jsonrpc":"2.0","id":"view","method":"eth_call","params":[{},"latest"]},
		{"jsonrpc":"2.0","method":"eth_blockNumber"},
		{"jsonrpc":"2.0","id":9007199254740993,"method":"eth_blockNumber"}
	]`), "RPC forwarding timed out", 3)
	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"id":9007199254740993`)
	require.JSONEq(t, `[
		{"jsonrpc":"2.0","id":"view","error":{"code":-32000,"message":"RPC forwarding timed out"}},
		{"jsonrpc":"2.0","id":9007199254740993,"error":{"code":-32000,"message":"RPC forwarding timed out"}}
	]`, string(encoded))
	require.Nil(t, forwardingError([]byte(`{"jsonrpc":"2.0","method":"eth_blockNumber"}`), "RPC forwarding timed out", 3))
	response = forwardingError([]byte(`[
		{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"},
		{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber"}
	]`), "RPC forwarding timed out", 1)
	encoded, err = json.Marshal(response)
	require.NoError(t, err)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Batch too large"}}`, string(encoded))
}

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
