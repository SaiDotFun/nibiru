package router

import (
	"fmt"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var (
	bank = types.NewKVStoreKey("bank")
	wasm = types.NewKVStoreKey("wasm")
)

// store commits heights 1 through last. Every value names the store that
// served it and the height that wrote it.
func store(t *testing.T, name string, last int64) *rootmulti.Store {
	t.Helper()
	rs := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
	rs.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
	rs.MountStoreWithDB(wasm, types.StoreTypeIAVL, nil)
	require.NoError(t, rs.LoadLatestVersion())
	for h := int64(1); h <= last; h++ {
		b := rs.CacheMultiStore()
		for _, key := range []types.StoreKey{bank, wasm} {
			b.GetKVStore(key).Set([]byte("k"), []byte(fmt.Sprint(name, h)))
		}
		b.Write()
		rs.Commit()
	}
	return rs
}

func TestRouterPinsOneStorePerRequest(t *testing.T) {
	frozen, live := store(t, "iavl", 10), store(t, "flat", 15)
	flatCov, frozenCov := Coverage{First: 11, Last: 15}, Coverage{First: 3, Last: 10}
	r := Router[types.CacheMultiStore]{
		Flat:   Source[types.CacheMultiStore]{func() Coverage { return flatCov }, live.CacheMultiStoreWithVersion},
		Frozen: Source[types.CacheMultiStore]{func() Coverage { return frozenCov }, frozen.CacheMultiStoreWithVersion},
	}
	serves := func(height int64, want string) types.CacheMultiStore {
		t.Helper()
		view, err := r.At(height)
		require.NoError(t, err)
		for _, key := range []types.StoreKey{bank, wasm} {
			require.Equal(t, fmt.Sprint(want, height), string(view.GetKVStore(key).Get([]byte("k"))))
		}
		return view
	}
	fails := func(height int64, want error) {
		t.Helper()
		_, err := r.At(height)
		require.ErrorIs(t, err, want)
	}
	serves(3, "iavl")
	open := serves(10, "iavl")
	serves(11, "flat")
	serves(15, "flat")
	fails(2, flat.ErrPruned)
	fails(16, flat.ErrFutureHeight)

	// Backfill publishes older heights. An open request keeps its store, and
	// the next request moves.
	flatCov.First = 8
	require.Equal(t, "iavl10", string(open.GetKVStore(wasm).Get([]byte("k"))))
	serves(10, "flat")
	serves(7, "iavl")

	// Pruning the flat store past the frozen one leaves heights nobody has.
	flatCov.First = 13
	fails(12, ErrGap)
	serves(10, "iavl")

	// A store that fails is not replaced by the other one.
	flatCov = Coverage{First: 5, Last: 16}
	_, err := r.At(16)
	require.Error(t, err)
}
