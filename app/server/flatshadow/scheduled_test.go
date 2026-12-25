//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

func TestScheduled(t *testing.T) {
	// The predecessor has no next handler. Keep its early-binary check intact.
	successor := app.Upgrades
	defer func() { app.Upgrades = successor }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(successor), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	n := newNode(t)
	app.Upgrades = successor
	n.blocks(switchAt - 2)
	plan := upgradetypes.Plan{Name: scheduledName, Height: switchAt, Info: "trial"}
	handoff := func(file upgradetypes.Plan) {
		raw, err := json.Marshal(file)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename), raw, 0o600))
	}
	source, err := openSource(n.db, log.NewNopLogger())
	require.NoError(t, err)
	height, err := authorize(n.dir, source, nil)
	require.NoError(t, err)
	require.Zero(t, height)
	handoff(plan)
	height, err = authorize(n.dir, source, nil)
	require.NoError(t, err)
	require.Zero(t, height, "a file cannot authorize the switch")
	n.schedule(plan)
	n.blocks(1)
	require.NoError(t, n.db.Close())
	start := func(skipped ...int) (bool, error) {
		return ChooseScheduled(t.Context(), n.dir, false, skipped, func() (dbm.DB, error) { return dbm.NewDB("application", engine, n.dir) }, log.NewNopLogger())
	}
	require.NoError(t, os.Remove(filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename)))
	changed := plan
	changed.Name = "other"
	for _, kind := range []string{"missing", "stale", "malformed"} {
		if kind == "stale" {
			handoff(changed)
		}
		path := filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename)
		if kind == "malformed" {
			require.NoError(t, os.WriteFile(path, []byte("{"), 0600))
		}
		flat, err := start(switchAt)
		require.NoError(t, err)
		require.True(t, flat)
		restored, err := os.ReadFile(path)
		require.NoError(t, err)
		var got upgradetypes.Plan
		require.NoError(t, json.Unmarshal(restored, &got))
		require.Equal(t, plan, got)
		flat, err = start()
		require.NoError(t, err)
		require.True(t, flat)
	}
	n.runFlat()
	handoff(changed)
	require.NoError(t, os.Rename(filepath.Join(n.dir, "application.db"), filepath.Join(n.dir, "retained")))
	flat, err := start(switchAt)
	require.NoError(t, err)
	require.True(t, flat)
	require.NoError(t, os.Rename(filepath.Join(n.dir, "flat.db"), filepath.Join(n.dir, "missing")))
	_, err = start()
	require.ErrorContains(t, err, "missing")
}

func TestScheduledJoin(t *testing.T) {
	dir := t.TempDir()
	join, err := snapshotJoin(dir, true)
	require.NoError(t, err)
	require.True(t, join)
	join, err = snapshotJoin(dir, false)
	require.NoError(t, err)
	require.False(t, join)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "state.db"), 0700))
	_, err = snapshotJoin(dir, true)
	require.ErrorContains(t, err, "state.db")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0700))
	join, err = snapshotJoin(dir, true)
	require.NoError(t, err)
	require.False(t, join)
}

func TestActivationStaysIAVL(t *testing.T) {
	for _, kind := range []string{"absent", "canceled", "replaced", "other-chain"} {
		t.Run(kind, func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			plan := upgradetypes.Plan{Name: scheduledName, Height: switchAt}
			if kind != "absent" {
				n.schedule(plan)
			}
			n.blocks(1)
			if kind == "canceled" || kind == "replaced" {
				cache := n.app.CommitMultiStore().CacheMultiStore()
				ctx := sdk.NewContext(cache, tmproto.Header{Height: n.height + 1, Time: n.time}, false, log.NewNopLogger())
				n.app.UpgradeKeeper.ClearUpgradePlan(ctx)
				cache.Write()
				if kind == "replaced" {
					plan.Height += 10
					n.schedule(plan)
				}
			}
			n.blocks(switchAt - 4)
			require.NoError(t, n.db.Close())
			chain := "nibiru-localnet-0"
			if kind == "other-chain" {
				chain = "other-chain-1"
			}
			require.NoError(t, os.WriteFile(filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename), []byte("{"), 0600))
			flat, err := ChooseActivation(t.Context(), n.dir, chain, false, func() (dbm.DB, error) { return dbm.NewDB("application", engine, n.dir) }, log.NewNopLogger(), nil)
			require.NoError(t, err)
			require.False(t, flat)
			require.NoDirExists(t, filepath.Join(n.dir, "flat.db"))
		})
	}
}

func TestActivationPrunedNoPlan(t *testing.T) {
	n := newNode(t)
	defer n.db.Close()
	n.app.CommitMultiStore().SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningEverything))
	n.blocks(25)
	_, err := planAt(n.db, 2)
	require.Error(t, err)
	source, err := openSource(n.db, log.NewNopLogger())
	require.NoError(t, err)
	height, err := authorize(n.dir, source, nil)
	require.NoError(t, err)
	require.Zero(t, height)
}

func TestActivationSnapshotFloor(t *testing.T) {
	n := newNode(t)
	defer n.db.Close()
	n.blocks(2)
	// Model a restored node that has only the current commit metadata.
	require.NoError(t, n.db.Delete([]byte("s/1")))
	source, err := openSource(n.db, log.NewNopLogger())
	require.NoError(t, err)
	height, err := authorize(n.dir, source, nil)
	require.NoError(t, err)
	require.Zero(t, height)
}
