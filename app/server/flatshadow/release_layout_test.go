//go:build pebbledb

package flatshadow

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// TestLiveFlatLayout is an opt-in release check. The entry selects compiled
// metadata only. It does not enable the upgrade on the queried chain.
func TestLiveFlatLayout(t *testing.T) {
	endpoint := os.Getenv("FLAT_LAYOUT_RPC")
	if endpoint == "" {
		t.Skip("set FLAT_LAYOUT_RPC to check a running IAVL chain")
	}
	entry, err := upgrades.FlatUpgrade(os.Getenv("FLAT_LAYOUT_ENTRY_CHAIN"))
	require.NoError(t, err)
	require.NotNil(t, entry, "FLAT_LAYOUT_ENTRY_CHAIN must select a compiled upgrade")
	rpc, err := rpchttp.NewWithTimeout(endpoint, "/websocket", 15)
	require.NoError(t, err)
	h, err := rpc.Header(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, h.Header)
	require.Equal(t, os.Getenv("FLAT_LAYOUT_CHAIN"), h.Header.ChainID)
	height := h.Header.Height - 1
	require.Positive(t, height)

	// The RPC has no store-list query. Probe the compiled stores and the
	// retired names, then prove the entire list against a single header.
	names := slices.Concat(entry.FlatStore.Stores, upgrades.Handler_v2_27{}.RetiredStoreNames())
	slices.Sort(names)
	info := types.CommitInfo{Version: height}
	var stores, extra, missing []string
	for _, name := range slices.Compact(names) {
		r, err := rpc.ABCIQueryWithOptions(t.Context(), "/store/"+name+"/key", []byte{1}, cmtrpcclient.ABCIQueryOptions{Height: height, Prove: true})
		require.NoError(t, err, name)
		res := r.Response
		expected := slices.Contains(entry.FlatStore.Stores, name)
		if res.Code != 0 && strings.Contains(res.Log, "no such store: "+name) {
			if expected {
				missing = append(missing, name)
			}
			continue
		}
		require.Zero(t, res.Code, "%s: %s", name, res.Log)
		require.Equal(t, height, res.Height)
		require.NotNil(t, res.ProofOps)
		require.NotEmpty(t, res.ProofOps.Ops)
		op := res.ProofOps.Ops[len(res.ProofOps.Ops)-1]
		require.Equal(t, types.ProofOpSimpleMerkleCommitment, op.Type)
		decoded, err := types.CommitmentOpDecoder(op)
		require.NoError(t, err)
		leaf := decoded.(types.CommitmentOp).Proof.GetExist()
		require.NotNil(t, leaf)
		require.Equal(t, name, string(leaf.Key))
		info.StoreInfos = append(info.StoreInfos, types.StoreInfo{Name: name, CommitId: types.CommitID{Hash: leaf.Value}})
		stores = append(stores, name)
		if !expected {
			extra = append(extra, name)
		}
	}
	require.Equal(t, []byte(h.Header.AppHash), info.Hash(), "incomplete or inconsistent live store inventory")
	t.Logf("chain=%s height=%d root=%X stores=%d extra=%v missing=%v", h.Header.ChainID, height, info.Hash(), len(stores), extra, missing)
	require.NoError(t, entry.ValidateFlatLayout(stores))
}
