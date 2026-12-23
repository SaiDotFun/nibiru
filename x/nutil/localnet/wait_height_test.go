package localnet

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpcserver "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
)

type submitBlockResult struct {
	Height int64 `json:"height"`
}

// newHeightCLI serves status, and test_submit_block when submit is set, with
// the RPC server the node uses.
func newHeightCLI(t *testing.T, status func() int64, submit func() (int64, error)) CLI {
	t.Helper()
	routes := map[string]*rpcserver.RPCFunc{
		"status": rpcserver.NewRPCFunc(func(*rpctypes.Context) (*coretypes.ResultStatus, error) {
			result := new(coretypes.ResultStatus)
			result.SyncInfo.LatestBlockHeight = status()
			return result, nil
		}, ""),
	}
	if submit != nil {
		routes["test_submit_block"] = rpcserver.NewRPCFunc(func(_ *rpctypes.Context, _ [][]byte) (*submitBlockResult, error) {
			height, err := submit()
			return &submitBlockResult{Height: height}, err
		}, "txs")
	}
	mux := http.NewServeMux()
	rpcserver.RegisterRPCFuncs(mux, routes, cmtlog.NewNopLogger())
	node := httptest.NewServer(mux)
	t.Cleanup(node.Close)

	var cli CLI
	statusClient, err := client.NewClientFromNode(node.URL)
	require.NoError(t, err)
	cli.ClientCtx = cli.ClientCtx.WithClient(statusClient)
	cli.rpc, err = rpcclient.New(node.URL)
	require.NoError(t, err)
	return cli
}

func TestWaitForHeightSubmitsBlocks(t *testing.T) {
	var height, submits atomic.Int64
	height.Store(4)
	// Nothing but test_submit_block moves this chain.
	cli := newHeightCLI(t, height.Load, func() (int64, error) {
		submits.Add(1)
		return height.Add(1), nil
	})
	next, err := cli.WaitForNextBlockVerbose()
	require.NoError(t, err)
	require.EqualValues(t, 5, next)
	require.EqualValues(t, 1, submits.Load())

	reached, err := cli.WaitForHeightWithTimeout(8, 5*time.Second)
	require.NoError(t, err)
	require.EqualValues(t, 8, reached)
	require.EqualValues(t, 4, submits.Load())

	// A height that is already there needs no block.
	reached, err = cli.WaitForHeightWithTimeout(3, 5*time.Second)
	require.NoError(t, err)
	require.EqualValues(t, 8, reached)
	require.EqualValues(t, 4, submits.Load())
}

func TestWaitForHeightPollsWithoutSubmit(t *testing.T) {
	var height atomic.Int64
	cli := newHeightCLI(t, func() int64 { return height.Add(1) }, nil)
	reached, err := cli.WaitForHeightWithTimeout(4, 5*time.Second)
	require.NoError(t, err)
	require.EqualValues(t, 4, reached)

	stuck := newHeightCLI(t, func() int64 { return 1 }, nil)
	reached, err = stuck.WaitForHeightWithTimeout(2, 50*time.Millisecond)
	require.ErrorContains(t, err, "timeout")
	require.EqualValues(t, 1, reached)
}

func TestWaitForHeightReportsSubmitFailure(t *testing.T) {
	cli := newHeightCLI(t, func() int64 { return 6 }, func() (int64, error) {
		return 0, errors.New("consensus stopped")
	})
	reached, err := cli.WaitForHeightWithTimeout(7, 5*time.Second)
	require.ErrorContains(t, err, "consensus stopped")
	require.EqualValues(t, 6, reached)
}
