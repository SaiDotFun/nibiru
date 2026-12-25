//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// schedule plans an upgrade in the next block, through the keeper and so in the
// real contract. Call it before the copy starts, which does not see this write.
func (n *node) schedule(plan upgradetypes.Plan) {
	n.t.Helper()
	cache := n.app.CommitMultiStore().CacheMultiStore()
	ctx := sdk.NewContext(cache, tmproto.Header{Height: n.height + 1, Time: n.time}, false, log.NewNopLogger())
	require.True(n.t, n.app.UpgradeKeeper.ContractActive(ctx))
	require.NoError(n.t, n.app.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	cache.Write()
}

func TestSwitchAndAPlannedUpgrade(t *testing.T) {
	setTime(t, &statusEvery, 10*time.Millisecond)
	for _, tc := range []struct {
		name    string
		plan    upgradetypes.Plan
		refused bool
	}{
		{name: "none"},
		{name: "at the switch", plan: upgradetypes.Plan{Name: "v9", Height: switchAt}, refused: true},
		{name: "after the switch", plan: upgradetypes.Plan{Name: "v9", Height: switchAt + 1}},
		{name: "at a time without a height", plan: upgradetypes.Plan{Name: "v9", Time: time.Now().AddDate(1, 0, 0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			if tc.plan.Name != "" {
				n.schedule(tc.plan)
			}
			n.blocks(1)
			plan, err := committedPlan(n.db)
			require.NoError(t, err)
			ctx := sdk.NewContext(n.app.CommitMultiStore().CacheMultiStore(), tmproto.Header{Height: n.height, Time: n.time}, false, log.NewNopLogger())
			want, _ := n.app.UpgradeKeeper.GetUpgradePlan(ctx)
			require.Equal(t, want, plan)

			s := n.start()
			n.blocks(1)
			if tc.refused { // long before the switch
				n.waitForStatus(false, `upgrade "v9" runs at height 8; choose a later height`)
			} else {
				n.waitForStatus(true, "")
			}
			n.blocks(switchAt - 1 - 4)
			n.stopCaughtUp(s)
			require.NoError(t, n.db.Close())
			if !tc.refused {
				n.requireSwitch()
				return
			}

			// A node without a copy or the file has the same state, and so the same answer.
			other := n.in(t.TempDir())
			require.NoError(t, os.CopyFS(filepath.Join(other.dir, "application.db"), os.DirFS(filepath.Join(n.dir, "application.db"))))
			flat, first := choose(n.dir, switchAt)
			require.ErrorContains(t, first, "choose a later height")
			require.False(t, flat)
			flat, err = choose(other.dir, switchAt)
			require.EqualError(t, err, first.Error())
			require.False(t, flat)
			require.NoFileExists(t, filepath.Join(other.dir, ownedFile), "nothing is recorded")

			for _, dir := range []string{n.dir, other.dir} {
				flat, err = choose(dir, switchAt+2)
				require.NoError(t, err)
				require.False(t, flat, "a later height leaves the node on IAVL")
			}
		})
	}
}

// A chain that has not moved its upgrades to the contract yet.
func TestCommittedPlanWithoutTheContract(t *testing.T) {
	db := dbm.NewMemDB()
	plan, err := committedPlan(db)
	require.NoError(t, err)
	require.Zero(t, plan)

	key := types.NewKVStoreKey(upgradetypes.StoreKey)
	store := rootmulti.NewStore(db, log.NewNopLogger())
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(types.NewKVStoreKey(wasmtypes.StoreKey), types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(types.NewKVStoreKey("bank"), types.StoreTypeIAVL, nil)
	require.NoError(t, store.LoadLatestVersion())
	store.Commit()
	plan, err = committedPlan(db)
	require.NoError(t, err)
	require.Zero(t, plan)

	want := upgradetypes.Plan{Name: "v9", Height: switchAt}
	raw, err := want.Marshal()
	require.NoError(t, err)
	store.GetCommitKVStore(key).Set(upgradetypes.PlanKey(), raw)
	store.Commit()
	plan, err = committedPlan(db)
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
	_, failed := planAt(n.db, 2)
	require.Error(t, failed, "and not a panic")

	s := &Shadow{}
	require.NoError(t, s.planned(nil))
	require.NoError(t, s.planned(failed), "the last answer")
	require.ErrorIs(t, s.planned(errUpgradePlanned), errUpgradePlanned)
	require.ErrorIs(t, s.planned(failed), errUpgradePlanned, "the last answer")
	s.planReadAt = time.Now().Add(-2 * statusStale)
	require.Equal(t, failed, s.planned(failed), "reads keep failing")
}

// The absence of a required tree cannot be treated as the absence of a plan.
func TestPlanRejectsIncompleteSource(t *testing.T) {
	for _, name := range []string{upgradetypes.StoreKey, wasmtypes.StoreKey} {
		db := dbm.NewMemDB()
		store := rootmulti.NewStore(db, log.NewNopLogger())
		store.MountStoreWithDB(types.NewKVStoreKey(name), types.StoreTypeIAVL, nil)
		require.NoError(t, store.LoadLatestVersion())
		store.Commit()
		_, err := committedPlan(db)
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
	for _, entry := range upgrades.AllUpgrades {
		if entry.FlatStore == nil {
			continue
		}
		require.NoError(t, entry.ValidateFlatLayout(stores))
		for _, chainID := range entry.FlatStore.ChainIDs {
			u, err := upgrades.FlatUpgrade(chainID)
			require.NoError(t, err)
			require.Equal(t, &entry, u)
		}
		require.Error(t, entry.ValidateFlatLayout(stores[1:]))
		changed := entry
		changed.StoreUpgrades.Added = []string{"extra"}
		require.Error(t, changed.ValidateFlatLayout(stores))
	}
}
