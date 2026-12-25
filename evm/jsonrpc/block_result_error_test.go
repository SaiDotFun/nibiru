package jsonrpc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/rpc/client/local"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
)

type noBlockResults struct{ *local.Local }

func (noBlockResults) BlockResults(context.Context, *int64) (*coretypes.ResultBlockResults, error) {
	return nil, errors.New("results are gone")
}

func TestBlockResultErrorNamesBlock(t *testing.T) {
	backend := &Backend{ctx: t.Context(), clientCtx: client.Context{Client: noBlockResults{}}}
	height := int64(42)
	_, err := backend.TendermintBlockResultByNumber(&height)
	require.EqualError(t, err, "block result not found: block number 42: results are gone")
}
