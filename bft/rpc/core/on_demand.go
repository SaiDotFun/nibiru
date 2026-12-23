package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	mempl "github.com/NibiruChain/nibiru/v2/bft/mempool"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpc "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	onDemandTimeout      = 5 * time.Second
	onDemandPollInterval = time.Millisecond
)

// OnDemandBlocks is the consensus state of a node with on_demand_blocks.
type OnDemandBlocks interface {
	HoldProposals(submit func())
	RequestBlock(height int64)
}

// AddOnDemandRoutes adds the test_submit_block route. The node calls it only
// with on_demand_blocks, which it accepts only on a localnet chain ID.
func (env *Environment) AddOnDemandRoutes(routes RoutesMap, blocks OnDemandBlocks) {
	routes["test_submit_block"] = rpc.NewRPCFunc(
		func(ctx *rpctypes.Context, txs []types.Tx) (*ctypes.ResultSubmitBlock, error) {
			return env.submitBlock(ctx.Context(), blocks, txs)
		}, "txs")
}

// submitBlock checks txs in order, commits those that pass CheckTx together in
// one block, and returns once the app has committed that block. With no txs it
// commits a block anyway, so a caller can move the chain forward. It returns an
// error if the accepted txs did not all land in the same block.
func (env *Environment) submitBlock(ctx context.Context, blocks OnDemandBlocks, txs []types.Tx) (*ctypes.ResultSubmitBlock, error) {
	ctx, cancel := context.WithTimeout(ctx, onDemandTimeout)
	defer cancel()

	result := &ctypes.ResultSubmitBlock{Txs: make([]*ctypes.ResultBroadcastTx, 0, len(txs))}
	var (
		accepted []types.Tx
		err      error
	)
	// Read the height before the hold. Consensus can wait for the hold with its
	// state locked, so reading that state inside the hold would deadlock.
	start := env.ConsensusState.GetLastHeight()
	blocks.HoldProposals(func() {
		for i, tx := range txs {
			var check *abci.ResponseCheckTx
			if check, err = env.checkTxSync(ctx, tx); err != nil {
				err = fmt.Errorf("tx %d: %w", i, err)
				return
			}
			result.Txs = append(result.Txs, &ctypes.ResultBroadcastTx{
				Code: check.Code, Data: check.Data, Log: check.Log, Codespace: check.Codespace, Hash: tx.Hash(),
			})
			if check.Code == abci.CodeTypeOK {
				accepted = append(accepted, tx)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if len(txs) > 0 && len(accepted) == 0 {
		return result, nil
	}

	ticker := time.NewTicker(onDemandPollInterval)
	defer ticker.Stop()
	for next := start + 1; ; {
		for ; next <= env.ConsensusState.GetLastHeight(); next++ {
			found := 0
			if len(accepted) > 0 {
				block := env.BlockStore.LoadBlock(next)
				if block == nil {
					return nil, fmt.Errorf("block %d is missing", next)
				}
				for _, tx := range accepted {
					if block.Txs.Index(tx) >= 0 {
						found++
					}
				}
				if found == 0 {
					continue
				}
			}
			if found != len(accepted) {
				return nil, fmt.Errorf("block %d has %d of %d submitted txs", next, found, len(accepted))
			}
			result.Height = next
			return result, nil
		}
		if len(accepted) == 0 {
			blocks.RequestBlock(start + 1)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for a block after height %d: %w", start, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (env *Environment) checkTxSync(ctx context.Context, tx types.Tx) (*abci.ResponseCheckTx, error) {
	resCh := make(chan *abci.ResponseCheckTx, 1)
	if err := env.Mempool.CheckTx(tx, func(res *abci.ResponseCheckTx) { resCh <- res }, mempl.TxInfo{}); err != nil {
		return nil, err
	}
	select {
	case res := <-resCh:
		return res, nil
	case <-ctx.Done():
		return nil, errors.Join(errors.New("no CheckTx response"), ctx.Err())
	}
}
