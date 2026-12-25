package tx

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
)

// prunedBlockNode has a transaction in its index but not the block, or has
// neither when txErr is set.
type prunedBlockNode struct {
	client.TendermintRPC
	txErr error
}

func (n prunedBlockNode) Tx(context.Context, []byte, bool) (*coretypes.ResultTx, error) {
	return &coretypes.ResultTx{Height: 1}, n.txErr
}

func (n prunedBlockNode) TxSearch(context.Context, string, bool, *int, *int, string) (*coretypes.ResultTxSearch, error) {
	return &coretypes.ResultTxSearch{Txs: []*coretypes.ResultTx{{Height: 1}}, TotalCount: 1}, nil
}

func (n prunedBlockNode) Block(_ context.Context, height *int64) (*coretypes.ResultBlock, error) {
	return nil, fmt.Errorf("height %d is not available, lowest height is 4", *height)
}

// The block is only needed for its time, but without it the queries return
// nothing of the transaction that the node has.
func TestTxQueriesFailWithoutBlock(t *testing.T) {
	const missing = "height 1 is not available, lowest height is 4"
	ctx := client.Context{}.WithClient(prunedBlockNode{})
	_, err := QueryTx(ctx, "AB")
	require.EqualError(t, err, missing)
	_, err = QueryTxsByEvents(ctx, []string{"tx.height=1"}, 1, 1, "")
	require.EqualError(t, err, missing)

	server := NewTxServer(ctx, nil, nil)
	_, err = server.GetTx(t.Context(), &txtypes.GetTxRequest{Hash: "AB"})
	require.EqualError(t, err, missing)
	require.Equal(t, codes.Unknown, status.Code(err))

	unknown := client.Context{}.WithClient(prunedBlockNode{txErr: errors.New("tx (AB) not found")})
	_, err = NewTxServer(unknown, nil, nil).GetTx(t.Context(), &txtypes.GetTxRequest{Hash: "AB"})
	require.Equal(t, codes.NotFound, status.Code(err))
}
