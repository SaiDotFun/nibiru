package rpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	tmbytes "github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	tmtypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

type failingProofNode struct {
	client.TendermintRPC
	err error
}

func (n failingProofNode) ABCIQueryWithOptions(context.Context, string, tmbytes.HexBytes, cmtrpcclient.ABCIQueryOptions) (*tmtypes.ResultABCIQuery, error) {
	return &tmtypes.ResultABCIQuery{Response: sdkerrors.QueryResult(n.err, false)}, nil
}

func TestGetProofErrors(t *testing.T) {
	const gone = "state proofs are no longer available for block 94"
	for _, tc := range []struct{ name, cause, want string }{
		{"flat block", "the flat store has no proofs", gone},
		{"released block", "flat: height is outside retained history: IAVL has released the height: 94", gone},
		{"expired block", "flat: height is outside retained history: 94", gone},
		// IAVL answers alike for a pruned block and one that is not committed yet.
		{"IAVL", "proof is unexpectedly empty; ensure height has not been pruned", "ensure height has not been pruned"},
		{"failed read", "router: load the frozen store: input/output error", "input/output error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientCtx := client.Context{
				Client: failingProofNode{err: sdkerrors.Wrap(sdkerrors.ErrInvalidRequest, tc.cause)},
				Height: 94,
			}
			_, _, err := QueryClient{}.GetProof(clientCtx, "acc", []byte("key"))
			if tc.want == gone {
				require.EqualError(t, err, gone)
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), gone)
		})
	}
}
