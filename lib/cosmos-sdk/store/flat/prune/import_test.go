//go:build pebbledb

package prune_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// importedNode is a flat store that began as an import of an IAVL database.
type importedNode struct {
	db    *pebble.DB
	store *multi.Store
	key   *types.KVStoreKey
}

func (n *importedNode) open(t *testing.T, opts pruningtypes.PruningOptions) {
	t.Helper()
	n.store = multi.NewStore(n.db, log.NewNopLogger())
	n.store.SetPruning(opts)
	n.key = types.NewKVStoreKey("bank")
	n.store.MountStoreWithDB(n.key, types.StoreTypeIAVL, nil)
	require.NoError(t, n.store.LoadLatestVersion())
}

// writeBlock applies the same random writes to a store and, if it is not nil,
// to the expected state.
func writeBlock(seed int64, store types.KVStore, expected map[string]string) {
	rng := rand.New(rand.NewSource(seed))
	for range 20 {
		key := fmt.Sprintf("key-%d", rng.Intn(60))
		value := fmt.Sprint(rng.Int63())
		if rng.Intn(4) == 0 {
			store.Delete([]byte(key))
			delete(expected, key)
			continue
		}
		store.Set([]byte(key), []byte(value))
		if expected != nil {
			expected[key] = value
		}
	}
}

// An import at height H has no history at or below H, so H is the oldest
// readable height until the cutoff passes it.
func TestPruningAcrossImportHeight(t *testing.T) {
	const importHeight, keep, interval = 20, 10, 10
	source := dbm.NewMemDB()
	iavl := rootmulti.NewStore(source, log.NewNopLogger())
	iavlKey := types.NewKVStoreKey("bank")
	iavl.MountStoreWithDB(iavlKey, types.StoreTypeIAVL, nil)
	require.NoError(t, iavl.LoadLatestVersion())
	states := []map[string]string{{}} // by height
	commit := func(store types.KVStore) {
		next := maps.Clone(states[len(states)-1])
		writeBlock(int64(len(states)), store, next)
		states = append(states, next)
	}
	for range importHeight {
		commit(iavl.GetKVStore(iavlKey))
		iavl.Commit()
	}

	startImport := func(opts pruningtypes.PruningOptions) *importedNode {
		t.Helper()
		db, err := dbm.NewPebbleDB("application", t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		_, err = live.Import(context.Background(), source, db, live.Options{})
		require.NoError(t, err)
		_, err = multi.Adopt(db.DB(), importHeight, time.Unix(1, 0))
		require.NoError(t, err)
		n := &importedNode{db: db.DB()}
		n.open(t, opts)
		return n
	}
	settings := pruningtypes.NewCustomPruningOptions(keep, interval)
	pruned := startImport(settings)
	archive := startImport(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	defer func() { require.NoError(t, archive.store.Close()) }()

	requireRange := func(oldest, tip int64) {
		t.Helper()
		_, err := history.NewReader(pruned.db, oldest-1)
		require.ErrorIs(t, err, flat.ErrPruned, "height %d", oldest-1)
		for height := oldest; height <= tip; height++ {
			reader, err := history.NewReader(pruned.db, height)
			require.NoError(t, err, "height %d", height)
			iter, err := reader.Iterator("bank", nil, nil, false)
			require.NoError(t, err)
			got := map[string]string{}
			for ; iter.Valid(); iter.Next() {
				got[string(iter.Key())] = string(iter.Value())
			}
			require.NoError(t, iter.Error())
			require.NoError(t, iter.Close())
			require.NoError(t, reader.Close())
			require.Equal(t, states[height], got, "height %d", height)
			_, err = pruned.store.GetCommitInfo(height)
			require.NoError(t, err, "commit info %d", height)
		}
	}

	requireRange(importHeight, importHeight)
	for tip := int64(importHeight + 1); tip <= 60; tip++ {
		commit(pruned.store.GetCommitKVStore(pruned.key))
		writeBlock(tip, archive.store.GetCommitKVStore(archive.key), nil)
		require.Equal(t, archive.store.Commit(), pruned.store.Commit(), "app hash at %d", tip)
		if tip%interval != 0 {
			continue
		}
		require.Eventually(t, func() bool {
			cutoff, err := prune.Cutoff(pruned.db)
			return err == nil && cutoff == tip-keep
		}, 30*time.Second, time.Millisecond)
		// The import height itself expires only when the cutoff rises above it.
		requireRange(max(importHeight, tip-keep), tip)

		// Restart on both sides of the import height.
		require.NoError(t, pruned.store.Close())
		pruned.open(t, settings)
		require.Equal(t, archive.store.LastCommitID(), pruned.store.LastCommitID())
	}
	_, err := pruned.store.GetCommitInfo(importHeight)
	require.Error(t, err)
	require.ErrorIs(t, pruned.store.RollbackToVersion(importHeight), flat.ErrPruned)
	require.NoError(t, pruned.store.Close())
}
