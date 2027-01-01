package types

import (
	"bytes"
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// Pure store experiment. The app still needs IBC until its hooks, module
// accounts and external obligations have been dealt with independently.
func TestDetachRetiredStores(t *testing.T) {
	live := []string{"acc", "bank", "consensus", "crisis", "distribution", "epochs", "evidence", "evm", "feegrant", "gov", "inflation", "oracle", "params", "slashing", "staking", "sudo", "tokenfactory", "upgrade", "wasm"}
	retired := []string{"08-wasm", "authz", "capability", "devgas", "feeibc", "ibc", "icacontroller", "icahost", "transfer"}
	open := func(dir string) dbm.DB {
		db, err := dbm.NewGoLevelDB("application", dir)
		require.NoError(t, err)
		return db
	}
	mount := func(db dbm.DB, legacy bool) *rootmulti.Store {
		ms := rootmulti.NewStore(db, log.NewNopLogger())
		names := live
		if legacy {
			names = append(names, retired...)
		}
		for _, name := range names {
			ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
		}
		return ms
	}
	size := func(dir string) int64 {
		var n int64
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			stat, err := d.Info()
			if err == nil {
				n += stat.Size()
			}
			return err
		}))
		return n
	}
	var reference []storetypes.CommitID
	for _, mode := range []string{"delete", "detach", "replay"} {
		dir := t.TempDir()
		db := open(dir)
		ms := mount(db, true)
		require.NoError(t, ms.LoadLatestVersion())
		counts := map[string]uint64{"bank": 1, "ibc": 10000, "authz": 1, "capability": 1, "devgas": 1, "icahost": 1, "transfer": 1}
		if os.Getenv("NIBIRU_RETIREMENT_FULL") == "1" {
			// Mainnet at 52,995,955. Only the retiring key counts are real.
			counts["ibc"], counts["authz"], counts["capability"], counts["transfer"] = 138856, 409, 15, 16
		}
		for name, count := range counts {
			store := ms.GetKVStore(ms.StoreKeysByName()[name])
			for i := uint64(0); i < count; i++ {
				store.Set(binary.BigEndian.AppendUint64(nil, i), bytes.Repeat([]byte{byte(i)}, 128))
			}
		}
		first := ms.Commit()
		require.NoError(t, db.Close())
		db = open(dir)
		loader := UpgradeStoreLoader(2, &storetypes.StoreUpgrades{Deleted: retired})
		start := time.Now()
		ms = mount(db, mode == "delete")
		require.NoError(t, loader(ms))
		require.Equal(t, first, ms.LastCommitID())
		bank := ms.StoreKeysByName()["bank"]
		ms.GetKVStore(bank).Set([]byte("key"), []byte("paid"))
		if mode == "replay" {
			// Interrupt after the bank saved H but before the global commit.
			ms.GetCommitKVStore(bank).Commit()
			require.NoError(t, db.Close())
			db = open(dir)
			ms = mount(db, false)
			require.NoError(t, loader(ms))
			require.Equal(t, first, ms.LastCommitID())
			ms.GetKVStore(ms.StoreKeysByName()["bank"]).Set([]byte("key"), []byte("paid"))
		}
		expected := ms.WorkingHash()
		second := ms.Commit()
		elapsed := time.Since(start)
		require.Equal(t, expected, second.Hash)
		info, err := ms.GetCommitInfo(2)
		require.NoError(t, err)
		require.Len(t, info.StoreInfos, len(live))
		for _, name := range retired {
			require.Nil(t, ms.GetStoreByName(name))
		}
		var buf bytes.Buffer
		require.NoError(t, ms.Snapshot(2, protoio.NewDelimitedWriter(&buf)))
		cleanDir := t.TempDir()
		clean := open(cleanDir)
		restored := mount(clean, false)
		require.NoError(t, restored.LoadLatestVersion())
		_, err = restored.Restore(2, snapshottypes.CurrentFormat, protoio.NewDelimitedReader(&buf, 1<<20))
		require.NoError(t, err)
		require.Equal(t, second, restored.LastCommitID())
		for _, name := range retired {
			it, err := dbm.NewPrefixDB(clean, []byte("s/k:"+name+"/")).Iterator(nil, nil)
			require.NoError(t, err)
			require.False(t, it.Valid(), name)
			require.NoError(t, it.Error())
			require.NoError(t, it.Close())
		}
		third := ms.Commit()
		require.Equal(t, third, restored.Commit())
		require.NoError(t, db.Close())
		require.NoError(t, clean.Close())
		t.Logf("%s: load through H commit %s, database %d bytes, clean restore %d bytes", mode, elapsed, size(dir), size(cleanDir))
		ids := []storetypes.CommitID{first, second, third}
		if reference == nil {
			reference = ids
		}
		require.Equal(t, reference, ids)
	}
}
