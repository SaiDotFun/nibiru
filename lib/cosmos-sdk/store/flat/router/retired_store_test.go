//go:build pebbledb

package router_test

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// An upgrade at height 6 dropped a store before the switch. Heights below it
// must stay readable when the IAVL read boundary moves below that upgrade.
func TestReadsBelowADroppedStore(t *testing.T) {
	for _, keep := range []int64{last, 7, 3} {
		t.Run(fmt.Sprintf("boundary=%d", keep), func(t *testing.T) {
			dir := t.TempDir()
			iavlDB := openPebble(t, dir, "application", false)
			old := baseapp.NewBaseApp("router", log.NewNopLogger(), iavlDB, nil)
			old.MountStores(bankKey, wasmKey, memKey, types.NewKVStoreKey("gone"))
			require.NoError(t, old.LoadLatestVersion())
			for range 3 {
				block(old)
			}
			root := bytes.Clone(old.LastCommitID().Hash)
			for range 2 {
				block(old)
			}
			iavl := openApp(t, iavlDB, false)
			for iavl.LastBlockHeight() < last {
				block(iavl)
			}
			flatDB := openPebble(t, dir, "flat", false)
			_, err := live.Import(t.Context(), iavlDB, flatDB, live.Options{})
			require.NoError(t, err)
			_, err = multi.Adopt(flatDB.DB(), last, time.Unix(1000*last, 0).UTC())
			require.NoError(t, err)
			require.NoError(t, flatDB.Close())
			require.NoError(t, iavlDB.Close())

			n := openSwitched(t, dir)
			defer n.close(t)
			_, err = n.routed.Retire(keep)
			require.NoError(t, err)
			ctx, err := n.app.CreateQueryContext(3, false)
			require.NoError(t, err)
			require.NotEmpty(t, dump(ctx, bankKey))
			res := n.app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: 3})
			require.Zero(t, res.Code, res.Log)
			gone := n.app.Query(abci.RequestQuery{Path: "/store/gone/key", Data: []byte{1, 1}, Height: 3})
			require.NotZero(t, gone.Code)

			// Verify an inclusion proof against the original height 3 commit.
			it := ctx.KVStore(bankKey).Iterator(nil, nil)
			defer it.Close()
			for it.Valid() && len(it.Value()) == 0 {
				it.Next()
			}
			require.True(t, it.Valid())
			proof := n.app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: it.Key(), Height: 3, Prove: true})
			require.Zero(t, proof.Code, proof.Log)
			require.Equal(t, it.Value(), proof.Value)
			require.NotNil(t, proof.ProofOps)
			require.NoError(t, rootmulti.DefaultProofRuntime().VerifyValue(proof.ProofOps, root, "/bank/"+string(it.Key()), proof.Value))
		})
	}
}
