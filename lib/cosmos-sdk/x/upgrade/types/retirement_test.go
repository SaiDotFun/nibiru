package types

import (
	"bytes"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Exercise the actual upgrade loader and IAVL on disposable LevelDB databases.
// Dropping a store from CommitInfo does not reclaim its old versions.
func TestStoreRetirement(t *testing.T) {
	open := func(dir string) dbm.DB {
		db, err := dbm.NewGoLevelDB("application", dir)
		require.NoError(t, err)
		return db
	}
	live, old := storetypes.NewKVStoreKey("live"), storetypes.NewKVStoreKey("retired")
	mount := func(db dbm.DB, includeOld bool) *rootmulti.Store {
		ms := rootmulti.NewStore(db, log.NewNopLogger())
		ms.MountStoreWithDB(live, storetypes.StoreTypeIAVL, nil)
		if includeOld {
			ms.MountStoreWithDB(old, storetypes.StoreTypeIAVL, nil)
		}
		return ms
	}
	oldData := func(db dbm.DB) bool {
		it, err := dbm.NewPrefixDB(db, []byte("s/k:retired/")).Iterator(nil, nil)
		require.NoError(t, err)
		defer it.Close()
		for ; it.Valid(); it.Next() {
			if bytes.Contains(it.Value(), []byte("retired-value")) {
				return true
			}
		}
		require.NoError(t, it.Error())
		return false
	}
	dir := t.TempDir()
	db := open(dir)
	before := mount(db, true)
	require.NoError(t, before.LoadLatestVersion())
	key := []byte("key")
	before.GetKVStore(live).Set(key, []byte("kept"))
	before.GetKVStore(old).Set(key, []byte("retired-value"))
	first := before.Commit()
	require.NoError(t, db.Close())

	db = open(dir)
	loader := UpgradeStoreLoader(2, &storetypes.StoreUpgrades{Deleted: []string{old.Name()}})
	transition := mount(db, true)
	require.NoError(t, loader(transition))
	require.Equal(t, first, transition.LastCommitID())
	require.Nil(t, transition.GetKVStore(old).Get(key))
	expected := transition.WorkingHash()
	second := transition.Commit()
	require.Equal(t, expected, second.Hash)
	require.Nil(t, transition.GetStoreByName(old.Name()))
	info, err := transition.GetCommitInfo(2)
	require.NoError(t, err)
	require.Len(t, info.StoreInfos, 1)
	require.Equal(t, live.Name(), info.StoreInfos[0].Name)
	require.NoError(t, db.Close())

	db = open(dir)
	defer db.Close()
	require.True(t, oldData(db))
	// A binary that always mounts the old key cannot restart at height 2.
	require.ErrorContains(t, loader(mount(db, true)), "version of store retired mismatch")
	restarted := mount(db, false)
	require.NoError(t, loader(restarted))
	require.Equal(t, second, restarted.LastCommitID())

	var snapshot bytes.Buffer
	require.NoError(t, restarted.Snapshot(2, protoio.NewDelimitedWriter(&snapshot)))
	clean := open(t.TempDir())
	defer clean.Close()
	restored := mount(clean, false)
	require.NoError(t, restored.LoadLatestVersion())
	_, err = restored.Restore(2, snapshottypes.CurrentFormat, protoio.NewDelimitedReader(&snapshot, 1<<20))
	require.NoError(t, err)
	require.False(t, oldData(clean))
	require.Equal(t, second, restored.LastCommitID())
	for _, ms := range []*rootmulti.Store{restarted, restored} {
		require.Equal(t, []byte("kept"), ms.GetKVStore(live).Get(key))
		ms.GetKVStore(live).Set(key, []byte("next"))
	}
	require.Equal(t, restarted.Commit(), restored.Commit())
}

// An empty IAVL tree still contributes a named leaf to the application hash.
// Simulate a restart after loading the transition but before its first commit.
func TestEmptyStoreRetirement(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	mount := func() *rootmulti.Store {
		ms := rootmulti.NewStore(db, log.NewNopLogger())
		for _, name := range []string{"bank", "feeibc"} {
			ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
		}
		return ms
	}
	before := mount()
	require.NoError(t, before.LoadLatestVersion())
	before.GetKVStore(before.StoreKeysByName()["bank"]).Set([]byte("key"), []byte("unchanged"))
	first := before.Commit()
	loader := UpgradeStoreLoader(2, &storetypes.StoreUpgrades{Deleted: []string{"feeibc"}})
	interrupted := mount()
	require.NoError(t, loader(interrupted))
	expected := interrupted.WorkingHash()
	require.NotEqual(t, first.Hash, expected)
	retry := mount()
	require.NoError(t, loader(retry))
	require.Equal(t, first, retry.LastCommitID())
	require.Equal(t, expected, retry.Commit().Hash)
	require.Nil(t, retry.GetStoreByName("feeibc"))
}

// Historical exports and rollback both walk the current store set. Check
// before emitting a partial snapshot or overwriting the old CommitInfo.
func TestRetiredStoreLayoutBoundary(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	bank := storetypes.NewKVStoreKey("bank")
	old := storetypes.NewKVStoreKey("transfer")
	ms := rootmulti.NewStore(db, log.NewNopLogger())
	ms.MountStoreWithDB(bank, storetypes.StoreTypeIAVL, nil)
	ms.MountStoreWithDB(old, storetypes.StoreTypeIAVL, nil)
	require.NoError(t, ms.LoadLatestVersion())
	ms.GetKVStore(old).Set([]byte("key"), []byte("legacy"))
	first := ms.Commit()
	require.NoError(t, ms.LoadLatestVersionAndUpgrade(&storetypes.StoreUpgrades{Deleted: []string{"transfer"}}))
	second := ms.Commit()
	exporter := rootmulti.NewStore(db, log.NewNopLogger())
	exporter.MountStoreWithDB(bank, storetypes.StoreTypeIAVL, nil)
	require.ErrorContains(t, exporter.LoadVersion(1), "store layout mismatch")
	require.NoError(t, exporter.LoadVersion(2))
	require.Equal(t, second, exporter.LastCommitID())
	var out bytes.Buffer
	require.ErrorContains(t, ms.Snapshot(1, protoio.NewDelimitedWriter(&out)), "store layout mismatch")
	require.Zero(t, out.Len())
	require.ErrorContains(t, ms.RollbackToVersion(1), "store layout mismatch")
	require.Equal(t, second, ms.LastCommitID())
	info, err := ms.GetCommitInfo(1)
	require.NoError(t, err)
	require.Equal(t, first, info.CommitID())
	ms.GetKVStore(bank).Set([]byte("key"), []byte("changed"))
	ms.Commit()
	require.NoError(t, ms.RollbackToVersion(2))
	require.Equal(t, second, ms.LastCommitID())
}
