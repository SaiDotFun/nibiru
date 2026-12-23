//go:build pebbledb

package backfill

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// A node switches from IAVL to the flat store, commits blocks there, and is
// backfilled afterwards. Heights on both sides of the switch stay readable.
func TestBackfillAfterSwitch(t *testing.T) {
	ctx := context.Background()
	stores := []string{"bank", "idle", "wasm"}
	c := newChain(t, 11)
	c.randomBlocks(150, "bank", "wasm")
	last := c.tip()

	dst, err := dbm.NewPebbleDB("flat", t.TempDir())
	require.NoError(t, err)
	defer dst.Close()
	_, err = live.Import(ctx, c.db, dst, live.Options{Workers: 2})
	require.NoError(t, err)
	_, err = multi.Adopt(dst.DB(), last, time.Unix(1, 0).UTC())
	require.NoError(t, err)

	keys := map[string]*types.KVStoreKey{}
	start := func() *multi.Store {
		s := multi.NewStore(dst.DB(), log.NewNopLogger())
		s.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
		for _, name := range stores {
			keys[name] = types.NewKVStoreKey(name)
			s.MountStoreWithDB(keys[name], types.StoreTypeIAVL, nil)
		}
		require.NoError(t, s.LoadLatestVersion())
		return s
	}
	block := func(s *multi.Store, value string) {
		st := maps.Clone(c.states[c.tip()])
		s.GetKVStore(keys["bank"]).Set([]byte("after"), []byte(value))
		st["bank/after"] = value
		s.GetKVStore(keys["wasm"]).Delete([]byte("001"))
		delete(st, "wasm/001")
		c.states = append(c.states, st)
		require.Equal(t, c.tip(), s.Commit().Version)
	}

	s := start()
	block(s, "1")
	block(s, "2")
	_, err = s.CacheMultiStoreWithVersion(last - 1)
	require.Error(t, err, "readable before the backfill")
	require.NoError(t, s.Close())

	require.NoError(t, Run(ctx, Config{Source: c.db, Dest: dst.DB(), Workers: 2}))

	s = start()
	block(s, "3")
	for h := int64(1); h <= c.tip(); h++ {
		ms, err := s.CacheMultiStoreWithVersion(h)
		require.NoError(t, err)
		got := state{}
		for _, name := range stores {
			it := ms.GetKVStore(keys[name]).Iterator(nil, nil)
			for ; it.Valid(); it.Next() {
				got[strings.Join([]string{name, string(it.Key())}, "/")] = string(it.Value())
			}
			require.NoError(t, it.Close())
		}
		require.Equal(t, c.states[h], got, "height %d", h)
	}
	require.NoError(t, s.Close())
}
