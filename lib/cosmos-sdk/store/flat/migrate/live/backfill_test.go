//go:build pebbledb

package live

import (
	"maps"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// A node switches from IAVL to the flat store, commits blocks there, and is
// backfilled afterwards. Heights on both sides of the switch stay readable.
func TestBackfillAfterSwitch(t *testing.T) {
	db := openPebble(t, t.TempDir(), &pebble.Options{})
	defer db.Close()
	c := newChain(t, db, true)
	const last = 40
	c.commitTo(last)

	dst := openPebble(t, t.TempDir(), &pebble.Options{})
	defer dst.Close()
	raw := dst.(*dbm.PebbleDB).DB()
	_, err := Import(t.Context(), db, dst, Options{Workers: 2})
	require.NoError(t, err)
	_, err = multi.Adopt(raw, last, time.Unix(1, 0).UTC())
	require.NoError(t, err)

	keys := map[string]*storetypes.KVStoreKey{}
	start := func() *multi.Store {
		s := multi.NewStore(raw, log.NewNopLogger())
		s.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
		for name := range c.keys {
			keys[name] = storetypes.NewKVStoreKey(name)
			s.MountStoreWithDB(keys[name], storetypes.StoreTypeIAVL, nil)
		}
		require.NoError(t, s.LoadLatestVersion())
		return s
	}
	var deleted string
	for deleted = range c.states[last]["wasm"] {
		break
	}
	block := func(s *multi.Store, value string) {
		next := state{}
		for name, records := range c.states[len(c.states)-1] {
			next[name] = maps.Clone(records)
		}
		s.GetKVStore(keys["bank"]).Set([]byte("after"), []byte(value))
		next["bank"]["after"] = value
		s.GetKVStore(keys["wasm"]).Delete([]byte(deleted))
		delete(next["wasm"], deleted)
		c.states = append(c.states, next)
		require.EqualValues(t, len(c.states)-1, s.Commit().Version)
	}

	s := start()
	block(s, "1")
	block(s, "2")
	_, err = s.CacheMultiStoreWithVersion(last - 1)
	require.Error(t, err, "readable before the backfill")
	require.NoError(t, s.Close())

	require.NoError(t, backfill.Run(t.Context(), backfill.Config{Source: db, Dest: raw, Workers: 2}))

	s = start()
	block(s, "3")
	for h := 1; h < len(c.states); h++ {
		ms, err := s.CacheMultiStoreWithVersion(int64(h))
		require.NoError(t, err)
		for name, want := range c.states[h] {
			got := map[string]string{}
			it := ms.GetKVStore(keys[name]).Iterator(nil, nil)
			for ; it.Valid(); it.Next() {
				got[string(it.Key())] = string(it.Value())
			}
			require.NoError(t, it.Close())
			require.Equal(t, want, got, "height %d, store %s", h, name)
		}
	}
	require.NoError(t, s.Close())
}
