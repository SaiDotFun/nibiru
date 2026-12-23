package memstore

import (
	"bytes"
	"math/rand"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// TestStoreMatchesMemDB runs random writes and range scans through branches of
// the store and compares every result with MemDB.
func TestStoreMatchesMemDB(t *testing.T) {
	key, transientKey := types.NewKVStoreKey("a"), types.NewTransientStoreKey("t")
	store := New(7, map[string][]Row{"a": {{[]byte{9}, []byte("seed")}}})
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(transientKey, types.StoreTypeTransient, nil)
	want := dbm.NewMemDB()
	require.NoError(t, want.Set([]byte{9}, []byte("seed")))

	rng := rand.New(rand.NewSource(1))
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
