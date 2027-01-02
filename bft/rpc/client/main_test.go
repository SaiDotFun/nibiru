package client_test

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	nm "github.com/NibiruChain/nibiru/v2/bft/node"
	rpctest "github.com/NibiruChain/nibiru/v2/bft/rpc/test"
)

var node *nm.Node

// holdTxs keeps transactions out of the blocks of the shared node.
var holdTxs atomic.Bool

// holdApp is a kvstore that proposes empty blocks while holdTxs is set.
type holdApp struct {
	*kvstore.Application
}

func (app holdApp) PrepareProposal(ctx context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	if holdTxs.Load() {
		return &abci.ResponsePrepareProposal{}, nil
	}
	return app.Application.PrepareProposal(ctx, req)
}

// holdMempool keeps new transactions in the mempool until the test ends, so
// that the test can read them there. Call it before the test adds one.
func holdMempool(t *testing.T) {
	t.Helper()
	holdTxs.Store(true)
	t.Cleanup(func() { holdTxs.Store(false) })
}

// startNode starts a node that waits longer than the usual test timeout of 40 ms
// for its own proposal. Before a proposal is complete, the node syncs several
// files to disk. If that takes longer than the timeout, it votes nil and starts
// another round, and on a busy disk it can miss round after round for seconds.
// A single validator does not wait for anything else, so this delays no block.
func startNode(app abci.Application, opts ...func(*rpctest.Options)) *nm.Node {
	rpctest.GetConfig(true).Consensus.TimeoutPropose = 10 * time.Second
	return rpctest.StartTendermint(app, opts...)
}

func TestMain(m *testing.M) {
	// start a CometBFT node (and kvstore) in the background to test against
	dir, err := os.MkdirTemp("/tmp", "rpc-client-test")
	if err != nil {
		panic(err)
	}

	app := kvstore.NewPersistentApplication(dir)
	// If testing block event generation
	// app.SetGenBlockEvents() // needs to be called here (see TestBlockSearch in rpc_test.go)
	node = startNode(holdApp{app})

	code := m.Run()

	// and shut down proper at the end
	rpctest.StopTendermint(node)
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
