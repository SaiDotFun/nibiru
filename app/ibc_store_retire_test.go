package app

import (
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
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

// TestRetireIBCStores shows how the IBC removal upgrade must treat the retired
// stores. Deleting them at the upgrade height and simply not mounting them
// give the same app hash, at the upgrade and after; Deleted only clears their
// current data. A binary that still mounts them refuses to load afterwards.
func TestRetireIBCStores(t *testing.T) {
	deleted := &storetypes.StoreUpgrades{Deleted: retiredIBCStoreKeys}

	// Upgrade binary mounts the retired stores once, with Deleted.
	dbDelete := newChainWithIBCStores(t)
	rs := openRetireStore(t, dbDelete, retiredIBCStoreKeys, 1, deleted)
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

	// A binary that still mounts them cannot load after the upgrade.
	remount := rootmulti.NewStore(dbDelete, log.NewNopLogger())
	for _, name := range append([]string{"bank"}, retiredIBCStoreKeys...) {
		remount.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	require.ErrorContains(t, remount.LoadLatestVersion(), "new stores should be added using StoreUpgrades")
}
