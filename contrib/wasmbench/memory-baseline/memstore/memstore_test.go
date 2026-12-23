package memstore

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// TestBaseApp runs blocks through the ABCI server that consensus calls.
func TestBaseApp(t *testing.T) {
	key, ctx := types.NewKVStoreKey("counter"), context.Background()
	store := New(4, map[string][]Row{"counter": {{[]byte("n"), []byte{100}}}})
	app := baseapp.NewBaseApp("counter", log.NewNopLogger(), dbm.NewMemDB(), nil,
		func(b *baseapp.BaseApp) { b.SetCMS(store) })
	app.SetCommitMultiStoreTracer(nil) // the app builder always calls this
	app.MountKVStores(map[string]*types.KVStoreKey{"counter": key})
	app.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
		n := ctx.KVStore(key).Get([]byte("n"))
		ctx.KVStore(key).Set([]byte("n"), []byte{n[0] + 1})
		return sdk.ResponseBeginBlock{}
	})
	require.NoError(t, app.LoadLatestVersion())
	server := app.ABCIServer()
	for height := int64(5); height <= 7; height++ {
		_, err := server.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: height, Time: time.Unix(height, 0)})
		require.NoError(t, err)
		_, err = server.Commit(ctx, &abci.RequestCommit{})
		require.NoError(t, err)
		require.Equal(t, height, app.LastBlockHeight())
		require.Equal(t, []byte{byte(96 + height)}, store.GetKVStore(key).Get([]byte("n")))
	}
}

// TestStoreMatchesMemDB runs random writes and range scans through branches of
// the store and compares every result with MemDB.
func TestStoreMatchesMemDB(t *testing.T) {
	for seed := range int64(20) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			compareWithMemDB(t, seed)
		})
	}
}

func compareWithMemDB(t *testing.T, seed int64) {
	key, transientKey := types.NewKVStoreKey("a"), types.NewTransientStoreKey("t")
	store := New(7, map[string][]Row{"a": {{[]byte{9}, []byte("seed")}}})
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(transientKey, types.StoreTypeTransient, nil)
	want := dbm.NewMemDB()
	require.NoError(t, want.Set([]byte{9}, []byte("seed")))

	rng := rand.New(rand.NewSource(seed))
	random := func() []byte {
		b := make([]byte, 1+rng.Intn(2))
		for i := range b {
			b[i] = byte(rng.Intn(12))
		}
		return b
	}
	for block := range 200 {
		branch := store.CacheMultiStore()
		for range 10 {
			k := random()
			if rng.Intn(3) == 0 {
				branch.GetKVStore(key).Delete(k)
				require.NoError(t, want.Delete(k))
			} else {
				v := random()
				branch.GetKVStore(key).Set(k, v)
				require.NoError(t, want.Set(k, v))
			}
		}
		branch.GetKVStore(transientKey).Set([]byte("k"), []byte("v"))
		branch.Write()
		require.Equal(t, int64(8+block), store.Commit().Version)
		require.False(t, store.GetKVStore(transientKey).Has([]byte("k")))

		for range 20 {
			start, end := random(), random()
			if rng.Intn(4) == 0 {
				start = nil
			}
			if rng.Intn(4) == 0 {
				end = nil
			}
			if start != nil && end != nil && bytes.Compare(start, end) > 0 {
				start, end = end, start
			}
			forward, err := want.Iterator(start, end)
			require.NoError(t, err)
			require.Equal(t, collect(t, forward), collect(t, store.GetKVStore(key).Iterator(start, end)))
			backward, err := want.ReverseIterator(start, end)
			require.NoError(t, err)
			require.Equal(t, collect(t, backward), collect(t, store.GetKVStore(key).ReverseIterator(start, end)))
			value, err := want.Get(end)
			if end != nil {
				require.NoError(t, err)
				require.Equal(t, value, store.GetKVStore(key).Get(end))
				require.Equal(t, value != nil, store.GetKVStore(key).Has(end))
			}
		}
	}
}

func collect(t *testing.T, it types.Iterator) (rows []Row) {
	for ; it.Valid(); it.Next() {
		rows = append(rows, Row{bytes.Clone(it.Key()), bytes.Clone(it.Value())})
	}
	require.NoError(t, it.Close())
	return rows
}
