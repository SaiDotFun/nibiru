package rootmulti

import (
	"fmt"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// WorkingHash must equal the hash the next Commit returns, for writes to
// IAVL, transient, and memory stores, and it must not commit anything.
func TestWorkingHashMatchesCommit(t *testing.T) {
	store := NewStore(dbm.NewMemDB(), log.NewNopLogger())
	iavl1 := types.NewKVStoreKey("iavl1")
	iavl2 := types.NewKVStoreKey("iavl2")
	trans := types.NewTransientStoreKey("trans")
	mem := types.NewMemoryStoreKey("mem")
	store.MountStoreWithDB(iavl1, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(iavl2, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(trans, types.StoreTypeTransient, nil)
	store.MountStoreWithDB(mem, types.StoreTypeMemory, nil)
	require.NoError(t, store.LoadLatestVersion())

	for block := 1; block <= 3; block++ {
		k := []byte(fmt.Sprintf("key-%d", block))
		store.GetCommitKVStore(iavl1).Set(k, []byte("one"))
		if block != 2 { // a block that leaves iavl2 unchanged
			store.GetCommitKVStore(iavl2).Set(k, []byte("two"))
		}
		store.GetCommitKVStore(trans).Set(k, []byte("transient"))
		store.GetCommitKVStore(mem).Set(k, []byte("memory"))

		working := store.WorkingHash()
		require.Equal(t, working, store.WorkingHash(), "block %d: stable", block)
		require.Equal(t, int64(block-1), store.LastCommitID().Version, "block %d: nothing committed", block)

		commit := store.Commit()
		require.Equal(t, int64(block), commit.Version)
		require.Equal(t, commit.Hash, working, "block %d", block)
	}

	// After a commit with no new writes, the working hash is the last hash.
	require.Equal(t, store.LastCommitID().Hash, store.WorkingHash())
}

// WorkingHash matches Commit at an upgrade that adds, renames, and deletes
// stores, and at a custom initial version.
func TestWorkingHashMatchesCommitAtUpgradeAndInitialVersion(t *testing.T) {
	db := dbm.NewMemDB()
	nothing := pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)
	store := newMultiStoreWithMounts(db, nothing)
	require.NoError(t, store.LoadLatestVersion())
	require.NoError(t, store.SetInitialVersion(5))
	for _, name := range []string{"store1", "store2", "store3"} {
		store.GetStoreByName(name).(types.KVStore).Set([]byte("k"), []byte(name))
	}
	working := store.WorkingHash()
	commit := store.Commit()
	require.Equal(t, int64(5), commit.Version)
	require.Equal(t, commit.Hash, working)

	upgraded, upgrades := newMultiStoreWithModifiedMounts(db, nothing)
	require.NoError(t, upgraded.LoadLatestVersionAndUpgrade(upgrades))
	upgraded.GetStoreByName("store4").(types.KVStore).Set([]byte("k"), []byte("added"))
	upgraded.GetStoreByName("restore2").(types.KVStore).Set([]byte("k2"), []byte("renamed"))
	working = upgraded.WorkingHash()
	commit = upgraded.Commit()
	require.Equal(t, int64(6), commit.Version)
	require.Equal(t, commit.Hash, working)
}

// FinalizeBlock reads the working hash after the block's writes; a write after
// an earlier read must show up in the next read.
func TestWorkingHashFollowsLaterWrites(t *testing.T) {
	store := newMultiStoreWithMounts(dbm.NewMemDB(), pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	require.NoError(t, store.LoadLatestVersion())
	kv := store.GetStoreByName("store1").(types.KVStore)
	kv.Set([]byte("a"), []byte("1"))
	before := store.WorkingHash()
	kv.Set([]byte("b"), []byte("2"))
	after := store.WorkingHash()
	require.NotEqual(t, before, after)
	require.Equal(t, store.Commit().Hash, after)
}

// After a crash between a store's commit and the metadata flush, that store is
// already at the next version when the block replays. Commit reuses its saved
// hash, so WorkingHash must too.
func TestWorkingHashOnReplayAfterPartialCommit(t *testing.T) {
	store := newMultiStoreWithMounts(dbm.NewMemDB(), pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	require.NoError(t, store.LoadLatestVersion())
	s1 := store.GetCommitKVStore(store.keysByName["store1"])
	s1.Set([]byte("k"), []byte("v"))
	s1.Commit()                      // store1 saved version 1; the multistore has not
	s1.Set([]byte("k"), []byte("v")) // the replayed block writes it again

	working := store.WorkingHash()
	commit := store.Commit()
	require.Equal(t, int64(1), commit.Version)
	require.Equal(t, commit.Hash, working)
}
