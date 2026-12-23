//go:build pebbledb

package prune_test

import (
	"context"
	"encoding/binary"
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
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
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

// Backfill walks down from the import height while blocks commit and the cutoff
// rises to meet it. Every height that both leave covered must be readable, and
// the next pass must remove whatever backfill wrote below the cutoff.
func TestPruningDuringBackfill(t *testing.T) {
	const importHeight, keep, interval = 300, 150, 10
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

	db, err := dbm.NewPebbleDB("application", t.TempDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = live.Import(context.Background(), source, db, live.Options{})
	require.NoError(t, err)
	_, err = multi.Adopt(db.DB(), importHeight, time.Unix(1, 0))
	require.NoError(t, err)
	n := &importedNode{db: db.DB()}
	n.open(t, pruningtypes.NewCustomPruningOptions(keep, interval))

	// Every published span lets one more block through, so commits, passes and
	// backfill interleave whatever the machine's speed.
	published := make(chan struct{}, importHeight)
	done := make(chan error, 1)
	go func() {
		done <- backfill.Run(context.Background(), backfill.Config{
			Source: source, Dest: n.db, Workers: 3,
			OnPublish: func(backfill.Progress) { published <- struct{}{} },
		})
	}()
	running := true
	for running {
		select {
		case err := <-done:
			require.NoError(t, err)
			running = false
		case <-published:
		case <-time.After(time.Millisecond):
		}
		commit(n.store.GetCommitKVStore(n.key))
		n.store.Commit()
	}
	// One more pass after backfill has ended.
	tip := int64(len(states) - 1)
	for last := tip + interval; tip < last || tip%interval != 0; tip++ {
		commit(n.store.GetCommitKVStore(n.key))
		n.store.Commit()
	}
	require.Eventually(t, func() bool {
		cutoff, err := prune.Cutoff(n.db)
		return err == nil && cutoff == tip-keep
	}, 30*time.Second, time.Millisecond)
	require.NoError(t, n.store.Close())
	// Close may stop the last pass early, so finish it here.
	pruner, err := prune.New(n.db, pruningtypes.NewCustomPruningOptions(keep, interval), 0)
	require.NoError(t, err)
	defer pruner.Close()
	_, err = pruner.Prune(context.Background(), tip)
	require.NoError(t, err)

	coverage, err := history.ReadCoverage(n.db)
	require.NoError(t, err)
	require.Equal(t, tip-keep, coverage.Oldest)
	for height := coverage.Oldest; height <= tip; height++ {
		reader, err := history.NewReader(n.db, height)
		require.NoError(t, err)
		for id := range 60 {
			key := fmt.Sprintf("key-%d", id)
			want, present := states[height][key]
			got, err := reader.Get("bank", []byte(key))
			require.NoError(t, err)
			require.Equal(t, present, got.Present, "height %d, %s", height, key)
			require.Equal(t, want, string(got.Bytes), "height %d, %s", height, key)
		}
		require.NoError(t, reader.Close())
	}

	// No list entry at or below the cutoff, no reverse record without its list
	// entry, and no commit info below the cutoff.
	count := func(lower, upper []byte) (total int) {
		t.Helper()
		iter, err := n.db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
		require.NoError(t, err)
		defer iter.Close()
		for iter.First(); iter.Valid(); iter.Next() {
			total++
		}
		require.NoError(t, iter.Error())
		return total
	}
	firstKept := binary.BigEndian.AppendUint64([]byte{flat.NSChanged}, uint64(coverage.Oldest+1))
	require.Zero(t, count([]byte{flat.NSChanged}, firstKept))
	require.Equal(t,
		count([]byte{flat.NSChanged}, []byte{flat.NSChanged + 1}),
		count([]byte{flat.NSHistory}, []byte{flat.NSHistory + 1}))
	require.Zero(t, count(history.CommitInfoKey(0), history.CommitInfoKey(coverage.Oldest)))
}
