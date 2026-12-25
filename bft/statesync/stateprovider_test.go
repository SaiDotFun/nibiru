package statesync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/light"
	lightprovider "github.com/NibiruChain/nibiru/v2/bft/light/provider"
	mockprovider "github.com/NibiruChain/nibiru/v2/bft/light/provider/mock"
	lightdb "github.com/NibiruChain/nibiru/v2/bft/light/store/db"
	cmtversion "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/version"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

// The light client accepts parameters that are right for the height in the
// answer. The state needs those of the height that was asked for.
func TestStateProvider_ConsensusParamsHeight(t *testing.T) {
	const chainID = "params"
	ctx, now := context.Background(), time.Now()
	params := types.DefaultConsensusParams()
	vals, keys := types.RandValidatorSet(1, 10)
	headers, sets := map[int64]*types.SignedHeader{}, map[int64]*types.ValidatorSet{}
	last := types.BlockID{}
	for h := int64(1); h <= 3; h++ {
		header := &types.Header{
			Version: cmtversion.Consensus{Block: version.BlockProtocol}, ChainID: chainID, Height: h,
			Time: now.Add(time.Duration(h-10) * time.Minute), LastBlockID: last,
			ValidatorsHash: vals.Hash(), NextValidatorsHash: vals.Hash(), ConsensusHash: params.Hash(),
			ProposerAddress: vals.Validators[0].Address,
		}
		last = types.BlockID{Hash: header.Hash(), PartSetHeader: types.PartSetHeader{Total: 1, Hash: header.Hash()}}
		commit, err := test.MakeCommit(last, h, 0, vals, keys, chainID, header.Time)
		require.NoError(t, err)
		headers[h], sets[h] = &types.SignedHeader{Header: header, Commit: commit}, vals
	}
	primary := mockprovider.New(chainID, headers, sets)
	lc, err := light.NewClient(ctx, chainID, light.TrustOptions{Period: time.Hour, Height: 1, Hash: headers[1].Hash()},
		primary, []lightprovider.Provider{mockprovider.New(chainID, headers, sets)}, lightdb.New(dbm.NewMemDB(), ""))
	require.NoError(t, err)

	for answered, ok := range map[int64]bool{2: true, 3: false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req rpctypes.RPCRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Equal(t, "consensus_params", req.Method)
			body, err := json.Marshal(rpctypes.NewRPCSuccessResponse(req.ID,
				&ctypes.ResultConsensusParams{BlockHeight: answered, ConsensusParams: *params}))
			require.NoError(t, err)
			_, _ = w.Write(body)
		}))
		provider := &lightClientStateProvider{lc: lc, initialHeight: 1, providers: map[lightprovider.Provider]string{primary: server.URL}}
		state, err := provider.State(ctx, 1)
		server.Close()
		if ok {
			require.NoError(t, err)
			require.EqualValues(t, 1, state.LastBlockHeight)
		} else {
			require.ErrorContains(t, err, "got consensus parameters for height 3 instead of 2")
		}
	}
}
