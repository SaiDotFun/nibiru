package node

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func onDemandConfig(t *testing.T, chainID string) *cfg.Config {
	config := test.ResetTestRootWithChainID("node_on_demand", chainID)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
	config.P2P.PexReactor = false
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	config.RPC.ListenAddress = "tcp://127.0.0.1:0"
	config.RPC.GRPCListenAddress = ""
	config.Consensus.OnDemandBlocks = true
	// The mode must not wait for this delay.
	config.Consensus.TimeoutCommit = time.Minute
	config.Consensus.SkipTimeoutCommit = false
	return config
}

func TestOnDemandBlocksRejectedOutsideLocalnet(t *testing.T) {
	for _, chainID := range []string{"cataclysm-1", "nibiru-testnet-2", "nibiru-devnet-1", "my-nibiru-localnet-0"} {
		t.Run(chainID, func(t *testing.T) {
			config := onDemandConfig(t, chainID)
			_, err := DefaultNewNode(config, log.NewNopLogger())
			require.ErrorContains(t, err, "on_demand_blocks requires a chain ID")

			config = onDemandConfig(t, chainID)
			config.Consensus.OnDemandBlocks = false
			_, err = DefaultNewNode(config, log.NewNopLogger())
			require.NoError(t, err)
		})
	}
}

func TestOnDemandBlocks(t *testing.T) {
	config := onDemandConfig(t, "nibiru-localnet-0")
	n, err := DefaultNewNode(config, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, n.Start())
	t.Cleanup(func() { require.NoError(t, n.Stop()) })

	client, err := rpcclient.New("http://" + n.rpcListeners[0].Addr().String())
	require.NoError(t, err)
	submit := func(txs ...types.Tx) (*coretypes.ResultSubmitBlock, error) {
		result := new(coretypes.ResultSubmitBlock)
		_, err := client.Call(context.Background(), "test_submit_block", map[string]interface{}{"txs": txs}, result)
		return result, err
	}
	height := n.consensusState.GetLastHeight

	require.Eventually(t, func() bool { return height() == 1 }, 5*time.Second, time.Millisecond)
	require.Never(t, func() bool { return height() > 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"an idle chain must not produce blocks")

	result, err := submit()
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Height)

	// A plain broadcast needs no timer and leaves no proof block behind.
	before := height()
	_, err = client.Call(context.Background(), "broadcast_tx_sync",
		map[string]interface{}{"tx": types.Tx("plain=1")}, new(coretypes.ResultBroadcastTx))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return height() == before+1 }, 5*time.Second, time.Millisecond)
	require.Never(t, func() bool { return height() > before+1 }, 100*time.Millisecond, 10*time.Millisecond)

	// Each batch shares one block while other clients keep the chain busy.
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				txs := make([]types.Tx, 5)
				for j := range txs {
					txs[j] = types.Tx(fmt.Sprintf("w%dx%dx%d=1", w, i, j))
				}
				result, err := submit(txs...)
				if err != nil {
					t.Error(err)
					return
				}
				block := n.blockStore.LoadBlock(result.Height)
				for _, tx := range txs {
					if block.Txs.Index(tx) < 0 {
						t.Errorf("block %d lacks %s", result.Height, tx)
					}
				}
			}
		}()
	}
	wg.Wait()

	// A tx the mempool already knows is refused without losing the others.
	result, err = submit(types.Tx("first=1"), types.Tx("plain=1"), types.Tx("third=1"))
	require.NoError(t, err)
	require.Len(t, result.Txs, 3)
	require.Zero(t, result.Txs[0].Code)
	require.NotZero(t, result.Txs[1].Code)
	require.Contains(t, result.Txs[1].Log, "tx already exists in cache")
	require.Zero(t, result.Txs[2].Code)
	block := n.blockStore.LoadBlock(result.Height)
	require.GreaterOrEqual(t, block.Txs.Index(types.Tx("first=1")), 0)
	require.GreaterOrEqual(t, block.Txs.Index(types.Tx("third=1")), 0)

	// CheckTx rejects a malformed tx without a block or an error.
	before = height()
	result, err = submit(types.Tx("malformed"))
	require.NoError(t, err)
	require.Zero(t, result.Height)
	require.NotZero(t, result.Txs[0].Code)
	require.Equal(t, before, height())
}

func TestSubmitBlockRouteNeedsOnDemandBlocks(t *testing.T) {
	config := onDemandConfig(t, "nibiru-localnet-0")
	config.Consensus.OnDemandBlocks = false
	config.RPC.Unsafe = true
	n, err := DefaultNewNode(config, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, n.Start())
	t.Cleanup(func() { require.NoError(t, n.Stop()) })
	client, err := rpcclient.New("http://" + n.rpcListeners[0].Addr().String())
	require.NoError(t, err)
	_, err = client.Call(context.Background(), "test_submit_block", nil, new(coretypes.ResultSubmitBlock))
	require.ErrorContains(t, err, "Method not found")
}
