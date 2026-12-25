package jsonrpc

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/client/local"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
)

// missingDataNode has block 4 unless blockErr is set, and no execution results.
type missingDataNode struct {
	*local.Local
	block      *cmttypes.Block
	blockErr   error
	resultsErr error
}

func (n missingDataNode) Block(context.Context, *int64) (*coretypes.ResultBlock, error) {
	if n.blockErr != nil {
		return nil, n.blockErr
	}
	return &coretypes.ResultBlock{Block: n.block}, nil
}

// BlockByHash answers like a node that does not know the hash or pruned the block.
func (n missingDataNode) BlockByHash(context.Context, []byte) (*coretypes.ResultBlock, error) {
	return &coretypes.ResultBlock{}, nil
}

func (n missingDataNode) BlockResults(context.Context, *int64) (*coretypes.ResultBlockResults, error) {
	return nil, n.resultsErr
}

type foundIndexer struct{ eth.EVMTxIndexer }

func (foundIndexer) GetByTxHash(common.Hash) (*eth.TxResult, error) {
	return &eth.TxResult{Height: 4}, nil
}

func (foundIndexer) GetByBlockAndIndex(int64, int32) (*eth.TxResult, error) {
	return &eth.TxResult{Height: 4}, nil
}

// An indexed transaction whose block or execution results are gone gives an error
// from some methods and null from others. Null is also the answer for a transaction
// that does not exist.
func TestEthMethodsWithMissingHistory(t *testing.T) {
	txBz, _, clientCtx := evmtest.NewEthTxMsgAsCmt(t)
	node := missingDataNode{
		block:      &cmttypes.Block{Header: cmttypes.Header{Height: 4}, Data: cmttypes.Data{Txs: cmttypes.Txs{txBz}}},
		resultsErr: errors.New("could not find results for height #4"),
	}
	noBlock := node
	noBlock.blockErr = errors.New("height 4 is not available, lowest height is 9")
	noBlock.resultsErr = noBlock.blockErr

	const null = "" // no error and a null result
	const blockGone = "block not found: tendermint client failed to get block 4: height 4 is not available, lowest height is 9"
	const resultsGone = "could not find results for height #4"
	for _, tc := range []struct {
		method           string
		call             func(b *Backend) (result any, isNull bool, err error)
		noBlock, noExecs string
	}{
		{"eth_getTransactionByHash", func(b *Backend) (any, bool, error) {
			tx, err := b.GetTransactionByHash(common.Hash{1})
			return tx, tx == nil, err
		}, blockGone, resultsGone},
		{"eth_getTransactionReceipt", func(b *Backend) (any, bool, error) {
			receipt, err := b.GetTransactionReceipt(common.Hash{1})
			return receipt, receipt == nil, err
		}, null, null},
		{"eth_getTransactionLogs", func(b *Backend) (any, bool, error) {
			logs, err := b.GetTransactionLogs(common.Hash{1})
			return logs, len(logs) == 0, err
		}, noBlock.blockErr.Error(), resultsGone}, // uses block results directly
		{"eth_getBlockByNumber", func(b *Backend) (any, bool, error) {
			block, err := b.GetBlockByNumber(rpc.BlockNumber(4), false)
			return block, block == nil, err
		}, blockGone, resultsGone},
		{"eth_getTransactionByBlockNumberAndIndex", func(b *Backend) (any, bool, error) {
			tx, err := b.GetTransactionByBlockNumberAndIndex(rpc.BlockNumber(4), 0)
			return tx, tx == nil, err
		}, blockGone, null},
	} {
		for name, state := range map[string]struct {
			node missingDataNode
			want string
		}{"no block": {noBlock, tc.noBlock}, "no results": {node, tc.noExecs}} {
			t.Run(tc.method+"/"+name, func(t *testing.T) {
				ctx := clientCtx
				ctx.Client = state.node
				result, isNull, err := tc.call(&Backend{
					ctx: t.Context(), clientCtx: ctx, logger: log.NewNopLogger(),
					chainID: big.NewInt(1), evmTxIndexer: foundIndexer{},
				})
				require.True(t, isNull, "%v", result)
				if state.want == null {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, state.want)
				}
			})
		}
	}

	t.Run("eth_getBlockByHash", func(t *testing.T) {
		ctx := clientCtx
		ctx.Client = node
		_, err := (&Backend{ctx: t.Context(), clientCtx: ctx}).GetBlockByHash(common.Hash{1}, false)
		require.ErrorIs(t, err, ErrNilBlockSuccess)
	})
}
