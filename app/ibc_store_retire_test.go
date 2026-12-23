package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// openRetireStore mounts "bank" plus extra stores on db and loads version ver
// with the given store upgrades.
func openRetireStore(t *testing.T, db dbm.DB, extra []string, ver int64, upgrades *storetypes.StoreUpgrades) *rootmulti.Store {
	t.Helper()
	rs := rootmulti.NewStore(db, log.NewNopLogger())
	for _, name := range append([]string{"bank"}, extra...) {
		rs.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	if upgrades == nil {
		upgrades = &storetypes.StoreUpgrades{}
	}
	require.NoError(t, rs.LoadVersionAndUpgrade(ver, upgrades))
	return rs
}

func writeAndCommit(rs *rootmulti.Store, name string, key, value []byte) storetypes.CommitID {
	rs.GetKVStore(rs.StoreKeysByName()[name]).Set(key, value)
	return rs.Commit()
}

// newChainWithIBCStores commits version 1 with data in bank and in every
// retired IBC store.
func newChainWithIBCStores(t *testing.T) dbm.DB {
	db := dbm.NewMemDB()
	rs := openRetireStore(t, db, retiredIBCStoreKeys, 0, nil)
	for _, name := range retiredIBCStoreKeys {
		rs.GetKVStore(rs.StoreKeysByName()[name]).Set([]byte("k"), []byte(name))
	}
	writeAndCommit(rs, "bank", []byte("balance"), []byte("1"))
	return db
}

// TestRetireIBCStores checks deletingStoreLoader for the IBC retirement
// upgrade. At the plan height it deletes the retired stores, with the same app
// hash as never mounting them, at the upgrade and after. Before the plan height
// it changes nothing. A binary that still mounts them refuses to load after.
func TestRetireIBCStores(t *testing.T) {
	deleted := &storetypes.StoreUpgrades{Deleted: retiredIBCStoreKeys}

	// The upgrade binary mounts only bank. Its loader for a plan at height 2
	// mounts the retired stores and deletes them.
	dbDelete := newChainWithIBCStores(t)
	rs := rootmulti.NewStore(dbDelete, log.NewNopLogger())
	rs.MountStoreWithDB(storetypes.NewKVStoreKey("bank"), storetypes.StoreTypeIAVL, nil)
	require.NoError(t, deletingStoreLoader(2, deleted, map[string]*storetypes.KVStoreKey{"bank": nil})(rs))
	hashDelete := writeAndCommit(rs, "bank", []byte("balance"), []byte("2"))
	info2, err := rs.GetCommitInfo(2)
	require.NoError(t, err)
	for _, info := range info2.StoreInfos {
		require.Equal(t, "bank", info.Name)
	}

	// Upgrade binary never mounts them.
	dbUnmount := newChainWithIBCStores(t)
	rs = openRetireStore(t, dbUnmount, nil, 1, nil)
	hashUnmount := writeAndCommit(rs, "bank", []byte("balance"), []byte("2"))
	require.Equal(t, hashDelete, hashUnmount)

	// Restarts after the upgrade, without the retired stores, agree.
	rs = openRetireStore(t, dbDelete, nil, 2, nil)
	afterDelete := writeAndCommit(rs, "bank", []byte("balance"), []byte("3"))
	rs = openRetireStore(t, dbUnmount, nil, 2, nil)
	afterUnmount := writeAndCommit(rs, "bank", []byte("balance"), []byte("3"))
	require.Equal(t, afterDelete, afterUnmount)

	// Before the plan height the same loader leaves the old stores alone.
	dbEarly := newChainWithIBCStores(t)
	rs = openRetireStore(t, dbEarly, retiredIBCStoreKeys, 1, nil)
	early := rootmulti.NewStore(dbEarly, log.NewNopLogger())
	for _, name := range append([]string{"bank"}, retiredIBCStoreKeys...) {
		early.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	all := map[string]*storetypes.KVStoreKey{"bank": nil}
	for _, name := range retiredIBCStoreKeys {
		all[name] = nil
	}
	require.NoError(t, deletingStoreLoader(5, deleted, all)(early))
	require.Equal(t, rs.LastCommitID(), early.LastCommitID())
	require.Equal(t, []byte("ibc"), early.GetKVStore(early.StoreKeysByName()["ibc"]).Get([]byte("k")))

	// Without the upgrade at the next height, a binary that does not mount
	// them refuses the old data instead of dropping the stores.
	for name, height := range map[string]int64{"no plan": 0, "plan later": 3} {
		rs := rootmulti.NewStore(newChainWithIBCStores(t), log.NewNopLogger())
		rs.MountStoreWithDB(storetypes.NewKVStoreKey("bank"), storetypes.StoreTypeIAVL, nil)
		upgrades := deleted
		if height == 0 {
			upgrades = &storetypes.StoreUpgrades{}
		}
		err := deletingStoreLoader(height, upgrades, map[string]*storetypes.KVStoreKey{"bank": nil})(rs)
		require.ErrorContains(t, err, "this binary does not mount it", name)
	}

	// A binary that still mounts them cannot load after the upgrade.
	remount := rootmulti.NewStore(dbDelete, log.NewNopLogger())
	for _, name := range append([]string{"bank"}, retiredIBCStoreKeys...) {
		remount.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	require.ErrorContains(t, remount.LoadLatestVersion(), "new stores should be added using StoreUpgrades")
}

// TestRetireIBCStoresAfterEarlierDeletion runs an earlier upgrade that already
// deleted feeibc, commits more blocks, then the IBC retirement. The loader
// must skip feeibc, which the commit no longer holds, and delete the rest.
func TestRetireIBCStoresAfterEarlierDeletion(t *testing.T) {
	db := newChainWithIBCStores(t)
	var rest []string
	for _, name := range retiredIBCStoreKeys {
		if name != "feeibc" {
			rest = append(rest, name)
		}
	}
	rs := openRetireStore(t, db, retiredIBCStoreKeys, 1,
		&storetypes.StoreUpgrades{Deleted: []string{"feeibc"}})
	writeAndCommit(rs, "bank", []byte("balance"), []byte("2"))
	rs = openRetireStore(t, db, rest, 2, nil)
	writeAndCommit(rs, "bank", []byte("balance"), []byte("3"))
	rs = openRetireStore(t, db, rest, 3, nil)
	writeAndCommit(rs, "bank", []byte("balance"), []byte("4"))

	rs = rootmulti.NewStore(db, log.NewNopLogger())
	rs.MountStoreWithDB(storetypes.NewKVStoreKey("bank"), storetypes.StoreTypeIAVL, nil)
	deleted := &storetypes.StoreUpgrades{Deleted: retiredIBCStoreKeys}
	require.NoError(t, deletingStoreLoader(5, deleted, map[string]*storetypes.KVStoreKey{"bank": nil})(rs))
	writeAndCommit(rs, "bank", []byte("balance"), []byte("5"))
	info, err := rs.GetCommitInfo(5)
	require.NoError(t, err)
	require.Len(t, info.StoreInfos, 1)
	require.Equal(t, "bank", info.StoreInfos[0].Name)
}

// TestNibiruAppStartsAtIBCRetirement starts the app at the IBC retirement
// height from a database whose last commit still holds the IBC stores. The
// app must load, drop them in its first commit, and restart afterwards.
func TestNibiruAppStartsAtIBCRetirement(t *testing.T) {
	home := t.TempDir()
	db := dbm.NewMemDB()
	opts := sims.AppOptionsMap{flags.FlagHome: home}

	// Version 1: the app's stores plus the IBC stores, as the old binary
	// committed them.
	keys := NewNibiruApp(log.NewNopLogger(), dbm.NewMemDB(), nil, false, opts).keys
	old := rootmulti.NewStore(db, log.NewNopLogger())
	for _, key := range keys {
		old.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	}
	for _, name := range retiredIBCStoreKeys {
		old.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, old.LoadLatestVersion())
	writeAndCommit(old, "ibc", []byte("k"), []byte("v"))

	// Without upgrade-info.json for the next height, the app refuses to start.
	require.PanicsWithError(t,
		"failed to load latest version: store 08-wasm is in the commit at height 1 "+
			"but this binary does not mount it: "+
			"run this binary only from the upgrade that deletes it",
		func() { NewNibiruApp(log.NewNopLogger(), db, nil, true, opts) })

	plan := upgradetypes.Plan{Name: upgrades.UpgradeIBCRetirement.UpgradeName, Height: 2}
	bz, err := json.Marshal(plan)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", upgradetypes.UpgradeInfoFilename), bz, 0o600))

	chain := NewNibiruApp(log.NewNopLogger(), db, nil, true, opts)
	require.EqualValues(t, 1, chain.LastBlockHeight())
	chain.CommitMultiStore().Commit()
	info, err := chain.CommitMultiStore().(*rootmulti.Store).GetCommitInfo(2)
	require.NoError(t, err)
	require.Len(t, info.StoreInfos, len(keys))
	for _, si := range info.StoreInfos {
		require.NotContains(t, retiredIBCStoreKeys, si.Name)
	}

	// Restart with the same upgrade-info.json, now behind the chain.
	restarted := NewNibiruApp(log.NewNopLogger(), db, nil, true, opts)
	require.EqualValues(t, 2, restarted.LastBlockHeight())
	require.Equal(t, chain.LastCommitID(), restarted.LastCommitID())
}
