// Command gonode runs a consensus node with a small application, for the tests
// of the Rust RPC server. It prints the RPC address once a few transactions are
// in blocks, and runs until its standard input closes.
//
// It makes no empty blocks, so the state stays the same until a test sends a
// transaction.
package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/client/local"
	rpctest "github.com/NibiruChain/nibiru/v2/bft/rpc/test"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// app adds to the key-value store what it never returns by itself.
type app struct{ *kvstore.Application }

func (a app) FinalizeBlock(
	ctx context.Context, req *abci.RequestFinalizeBlock,
) (*abci.ResponseFinalizeBlock, error) {
	res, err := a.Application.FinalizeBlock(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.Height == 2 {
		res.ConsensusParamUpdates = &cmtproto.ConsensusParams{
			Block: &cmtproto.BlockParams{MaxBytes: 2_000_000, MaxGas: -1},
		}
	}
	for i, tx := range req.Txs {
		result := res.TxResults[i]
		result.Log = "<ok> & \u2028 \b\f\x01 \"" + string(tx) + "\""
		result.GasWanted, result.GasUsed = 7, 5
		result.Events = append(result.Events,
			abci.Event{Type: "empty"},
			abci.Event{Type: "pending_ethereum_tx", Attributes: []abci.EventAttribute{
				{Key: "eth_hash", Value: fmt.Sprintf("0x%x", types.Tx(tx).Hash()), Index: true},
			}},
		)
	}
	return res, nil
}

func (a app) Query(ctx context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if req.Path == "/echo" {
		return &abci.ResponseQuery{
			Code: 3, Codespace: "echo", Key: req.Data, Height: req.Height, Info: fmt.Sprint(req.Prove),
		}, nil
	}
	return a.Application.Query(ctx, req)
}

func main() {
	config := rpctest.GetConfig()
	config.Consensus.CreateEmptyBlocks = false
	config.RPC.TimeoutBroadcastTxCommit = 5_000_000_000
	inner := kvstore.NewInMemoryApplication()
	inner.SetGenBlockEvents()
	node := rpctest.StartTendermint(app{inner}, rpctest.SuppressStdout)
	defer rpctest.StopTendermint(node)

	key := ed25519.GenPrivKeyFromSecret([]byte("second")).PubKey().Bytes()
	client := local.New(node)
	for _, tx := range []string{
		"name=satoshi",
		"html=<b>&amp;</b>",
		// A validator that never signs, so later commits have a gap.
		"val=ed25519!" + base64.StdEncoding.EncodeToString(key) + "!1",
		"last=1",
		"later=2",
	} {
		res, err := client.BroadcastTxCommit(context.Background(), types.Tx(tx))
		if err != nil || res.CheckTx.IsErr() || res.TxResult.IsErr() {
			fmt.Fprintln(os.Stderr, tx, res, err)
			os.Exit(1)
		}
	}
	// The last transaction changed the state, so one more block follows.
	for last := int64(0); last != node.BlockStore().Height(); time.Sleep(time.Second) {
		last = node.BlockStore().Height()
	}
	fmt.Println("http" + config.RPC.ListenAddress[len("tcp"):])
	_, _ = io.Copy(io.Discard, os.Stdin)
}
