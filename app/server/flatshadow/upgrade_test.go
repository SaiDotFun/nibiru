//go:build pebbledb

package flatshadow

import (
	"slices"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// A chain that has not moved its upgrades to the contract yet.
func TestCommittedPlanWithoutTheContract(t *testing.T) {
	db := dbm.NewMemDB()
	key := types.NewKVStoreKey(upgradetypes.StoreKey)
	store := rootmulti.NewStore(db, log.NewNopLogger())
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(types.NewKVStoreKey(wasmtypes.StoreKey), types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(types.NewKVStoreKey("bank"), types.StoreTypeIAVL, nil)
	require.NoError(t, store.LoadLatestVersion())
	store.Commit()
	plan, err := planAt(db, 1)
	require.NoError(t, err)
	require.Zero(t, plan)

	want := upgradetypes.Plan{Name: "v9", Height: switchAt}
	raw, err := want.Marshal()
	require.NoError(t, err)
	store.GetCommitKVStore(key).Set(upgradetypes.PlanKey(), raw)
	store.Commit()
	plan, err = planAt(db, 2)
	require.NoError(t, err)
	require.Equal(t, want.Height, plan.Height)
	require.Equal(t, want.Name, plan.Name)
}

// The node can prune the height while the status reads it.
func TestThePlanAtAPrunedHeight(t *testing.T) {
	n := newNode(t)
	n.app.CommitMultiStore().SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningEverything))
	n.blocks(25) // it prunes every 10 blocks
	_, err := planAt(n.db, n.height)
	require.NoError(t, err)
	_, err = planAt(n.db, 2)
	require.Error(t, err, "and not a panic")
}

// The absence of a required tree cannot be treated as the absence of a plan.
func TestPlanRejectsIncompleteSource(t *testing.T) {
	for _, name := range []string{upgradetypes.StoreKey, wasmtypes.StoreKey} {
		db := dbm.NewMemDB()
		store := rootmulti.NewStore(db, log.NewNopLogger())
		store.MountStoreWithDB(types.NewKVStoreKey(name), types.StoreTypeIAVL, nil)
		require.NoError(t, store.LoadLatestVersion())
		store.Commit()
		_, err := planAt(db, 1)
		require.ErrorContains(t, err, "extra persistent stores")
	}
}

// TestFlatReleaseLayout compares the release entry with the state committed by
// a real application before any upgrade is proposed.
func TestFlatReleaseLayout(t *testing.T) {
	n := newNode(t)
	defer n.db.Close()
	n.blocks(1)
	source, err := openSource(n.db, log.NewNopLogger())
	require.NoError(t, err)
	info, err := source.GetCommitInfo(source.last.Version)
	require.NoError(t, err)
	var stores []string
	for _, store := range info.StoreInfos {
		stores = append(stores, store.Name)
	}
	for _, chain := range []string{"cataclysm-1", "nibiru-testnet-2"} {
		entry, err := upgrades.FlatUpgrade(chain)
		require.NoError(t, err)
		require.Equal(t, &upgrades.Upgrade3_0_0, entry, chain)
	}
	for _, entry := range upgrades.AllUpgrades {
		if entry.FlatStore == nil {
			continue
		}
		// A new app mounts only the surviving stores. U-1 still has the retired trees.
		layout := slices.Concat(stores, entry.StoreUpgrades.Deleted)
		require.ElementsMatch(t, layout, entry.FlatStore.Stores)
		require.NoError(t, entry.ValidateFlatLayout(layout))
		t.Logf("upgrade=%s chains=%v stores=%d names=%v", entry.UpgradeName, entry.FlatStore.ChainIDs, len(layout), layout)
		for _, chainID := range entry.FlatStore.ChainIDs {
			u, err := upgrades.FlatUpgrade(chainID)
			require.NoError(t, err)
			require.Equal(t, &entry, u)
		}
		require.Error(t, entry.ValidateFlatLayout(layout[1:]))
		changed := entry
		changed.StoreUpgrades.Added = []string{"extra"}
		require.Error(t, changed.ValidateFlatLayout(layout))
	}
}
