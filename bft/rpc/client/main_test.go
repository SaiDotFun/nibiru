package client_test

import (
	"os"
	"testing"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	nm "github.com/NibiruChain/nibiru/v2/bft/node"
	rpctest "github.com/NibiruChain/nibiru/v2/bft/rpc/test"
)

var node *nm.Node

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
	node = startNode(app)

	code := m.Run()

	// and shut down proper at the end
	rpctest.StopTendermint(node)
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
