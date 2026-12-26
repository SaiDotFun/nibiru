//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"bytes"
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
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

func TestFirstImportReadError(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(1)
	require.NoError(t, n.db.Close())
	var events bytes.Buffer
	checks := &ConsensusChecks{FirstImport: func(height int64) (bool, error) {
		require.EqualValues(t, switchAt, height)
		return false, os.ErrPermission
	}}
	flat, err := ChooseActivation(t.Context(), n.dir, "nibiru-localnet-0", false, checks, func() (dbm.DB, error) {
		return dbm.NewDB("application", engine, n.dir)
	}, log.NewTMJSONLoggerNoTS(&events), nil)
	require.NoError(t, err)
	require.True(t, flat)
	require.Contains(t, events.String(), os.ErrPermission.Error())
	require.Contains(t, events.String(), `"mode":"unknown"`)
	require.Contains(t, events.String(), "previously released IAVL heights")
	require.Contains(t, events.String(), "comparing flat and IAVL store summaries")
}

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
	var events bytes.Buffer
	start := func(skipped ...int) (bool, error) {
		return ChooseScheduled(t.Context(), n.dir, false, skipped, func() (dbm.DB, error) { return dbm.NewDB("application", engine, n.dir) }, log.NewTMJSONLoggerNoTS(&events))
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
	require.Contains(t, events.String(), "importing the stopped application")
	require.NotContains(t, events.String(), "importing the stopped application again")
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
	join, err := snapshotJoin(dir, true, nil)
	require.NoError(t, err)
	require.True(t, join)
	join, err = snapshotJoin(dir, false, nil)
	require.NoError(t, err)
	require.False(t, join)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "state.db"), 0700))
	_, err = snapshotJoin(dir, true, nil)
	require.ErrorContains(t, err, "state.db")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0700))
	join, err = snapshotJoin(dir, true, nil)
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
			flat, err := ChooseActivation(t.Context(), n.dir, chain, false, nil, func() (dbm.DB, error) { return dbm.NewDB("application", engine, n.dir) }, log.NewNopLogger(), nil)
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

// A kill at any step of a scheduled switch leaves the node on IAVL or on flat.
// The next start finishes the switch by itself, and U gives the same state.
func TestActivationSurvivesAKill(t *testing.T) {
	successor := app.Upgrades
	defer func() { app.Upgrades = successor }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(successor), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	n := newNode(t)
	app.Upgrades = successor
	n.blocks(2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(switchAt - 3)
	last := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	t.Setenv(scheduleEnv, "1")
	var state []string
	var root []byte
	for _, step := range []string{"", "discarded", "import copy", "import verify", "imported", "adopted", "finishing", "holding", "comparing", "verified", "finished", "released"} {
		t.Run("at "+step, func(t *testing.T) {
			r := n.in(t.TempDir())
			r.t = t
			require.NoError(t, os.CopyFS(r.dir, os.DirFS(n.dir)))
			if step != "" {
				if step == "comparing" {
					// A completed non-direct copy must still compare before U.
					r.openDB()
					s := newChooser(r.dir, log.NewNopLogger())
					source, err := openSource(r.db, s.logger)
					require.NoError(t, err)
					require.NoError(t, s.claim())
					require.NoError(t, s.rebuild(t.Context(), r.db, source, false))
					require.NoError(t, r.db.Close())
				}
				killAt(t, r.dir, step)
				owns, err := OwnsStore(r.dir)
				require.NoError(t, err)
				require.Equal(t, step == "finished" || step == "released", owns)
			}
			closeStore := r.openReplay(true)
			defer closeStore()
			require.Equal(t, last, r.app.LastCommitID())
			pending, err := prune.PendingComparison(r.db.(pebbleBacked).DB())
			require.NoError(t, err)
			if step == "comparing" {
				require.Zero(t, pending)
			} else {
				require.EqualValues(t, switchAt-1, pending, "direct import must compare after U")
			}
			r.blocks(1)
			if step == "" {
				state, root = r.state(), r.app.LastCommitID().Hash
			}
			require.Equal(t, state, r.state())
			require.Equal(t, root, r.app.LastCommitID().Hash)
		})
	}
}

// An older binary that skips U clears the plan and records no completion. The
// real contract's records must still lead back to the plan at U-1.
func TestActivationFindsASkippedPlan(t *testing.T) {
	successor := app.Upgrades
	defer func() { app.Upgrades = successor }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(successor), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	n := newNode(t)
	defer func() { require.NoError(t, n.db.Close()) }()
	n.blocks(2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(switchAt - 3)
	cache := n.app.CommitMultiStore().CacheMultiStore()
	ctx := sdk.NewContext(cache, tmproto.Header{Height: switchAt, Time: n.time}, false, log.NewNopLogger())
	n.app.UpgradeKeeper.ClearUpgradePlan(ctx)
	cache.Write()
	for range 4 {
		n.blocks(1)
		require.NoError(t, os.WriteFile(filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename), []byte("{"), 0o600))
		source, err := openSource(n.db, log.NewNopLogger())
		require.NoError(t, err)
		height, err := authorize(n.dir, source, nil)
		require.NoError(t, err)
		require.EqualValues(t, switchAt, height, "at %d", n.height)
		raw, err := os.ReadFile(filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename))
		require.NoError(t, err)
		require.Contains(t, string(raw), scheduledName)
	}
}

// A switch left by a skipped plan must not decide a later upgrade.
func TestSupersededSwitch(t *testing.T) {
	successor := app.Upgrades
	defer func() { app.Upgrades = successor }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(successor), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	n := newNode(t)
	app.Upgrades = successor
	n.blocks(switchAt - 2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(1)
	tip := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	for _, kind := range []string{"recorded", "active", "same-height", "missing-latest", "bad-latest"} {
		t.Run(kind, func(t *testing.T) {
			old := newNode(t)
			base := 3
			if kind == "same-height" {
				base = switchAt - 2
			}
			old.blocks(base)
			require.NoError(t, old.db.Close())
			old.switchDirect()
			if kind != "recorded" {
				old.runFlat()
			}
			path := filepath.Join(old.dir, "application.db")
			require.NoError(t, os.Rename(path, path+".old"))
			require.NoError(t, os.CopyFS(path, os.DirFS(filepath.Join(n.dir, "application.db"))))
			if kind == "missing-latest" || kind == "bad-latest" {
				old.openDB()
				if kind == "missing-latest" {
					require.NoError(t, old.db.DeleteSync([]byte("s/latest")))
				} else {
					require.NoError(t, old.db.SetSync([]byte("s/latest"), []byte{0x80}))
				}
				require.NoError(t, old.db.Close())
			}
			s := newChooser(old.dir, log.NewNopLogger())
			s.tip = func(int64, []byte) (int64, []byte, error) { return tip.Version, []byte("wrong"), nil }
			u, err := upgrades.FlatUpgrade("nibiru-localnet-0")
			require.NoError(t, err)
			if kind == "active" {
				require.NoError(t, os.Rename(path, path+".saved"))
				flat, err := s.chooseStore(t.Context(), 0, nil, u, nil)
				require.ErrorContains(t, err, "application.db is missing")
				require.ErrorContains(t, err, "new snapshot")
				require.False(t, flat)
				require.EqualValues(t, base, old.importedAt())
				require.NoError(t, os.Rename(path+".saved", path))
			}
			_, err = s.chooseStore(t.Context(), 0, nil, u, nil)
			require.ErrorContains(t, err, "differs from consensus")
			require.EqualValues(t, base, old.importedAt())
			s.tip = func(int64, []byte) (int64, []byte, error) { return tip.Version, tip.Hash, nil }
			flat, err := s.chooseStore(t.Context(), 0, nil, u, nil)
			require.NoError(t, err)
			require.True(t, flat)
			require.EqualValues(t, switchAt-1, old.importedAt())
		})
	}
}

func TestSupersededWithoutPlan(t *testing.T) {
	current := newNode(t)
	current.blocks(switchAt - 1)
	tip := current.app.LastCommitID()
	require.NoError(t, current.db.Close())
	for _, kind := range []string{"recorded", "active", "interrupted"} {
		t.Run(kind, func(t *testing.T) {
			old := newNode(t)
			old.blocks(3)
			require.NoError(t, old.db.Close())
			old.switchDirect()
			if kind != "recorded" {
				old.runFlat()
			}
			if kind == "interrupted" {
				require.NoError(t, os.Rename(filepath.Join(old.dir, usedFile), filepath.Join(old.dir, "saved-marker")))
			}
			path := filepath.Join(old.dir, "application.db")
			require.NoError(t, os.Rename(path, path+".old"))
			require.NoError(t, os.CopyFS(path, os.DirFS(filepath.Join(current.dir, "application.db"))))
			open := func() (dbm.DB, error) { return OpenFrozen(old.dir) }
			s := newChooser(old.dir, log.NewNopLogger())
			u, err := upgrades.FlatUpgrade("nibiru-localnet-0")
			require.NoError(t, err)
			s.tip = func(int64, []byte) (int64, []byte, error) { return tip.Version, []byte("wrong"), nil }
			_, err = s.chooseStore(t.Context(), 0, open, u, nil)
			require.ErrorContains(t, err, "differs from consensus")
			require.EqualValues(t, 3, old.importedAt())
			s.tip = func(int64, []byte) (int64, []byte, error) { return tip.Version, tip.Hash, nil }
			for range 2 {
				flat, err := s.chooseStore(t.Context(), 0, open, u, nil)
				require.NoError(t, err)
				require.False(t, flat)
				owned, err := OwnsStore(old.dir)
				require.NoError(t, err)
				require.False(t, owned)
			}
			copies, err := filepath.Glob(filepath.Join(old.dir, "flat-superseded-*", "flat.db", "CURRENT"))
			require.NoError(t, err)
			require.Len(t, copies, 1)
			old.openDB()
			loaded, err := openSource(old.db, log.NewNopLogger())
			require.NoError(t, err)
			require.Equal(t, tip, loaded.last)
			require.NoError(t, old.db.Close())
		})
	}
}

func TestSupersededAhead(t *testing.T) {
	for _, kind := range []string{"active", "recorded", "new-plan", "two-ahead"} {
		t.Run(kind, func(t *testing.T) {
			old := newNode(t)
			old.blocks(3)
			require.NoError(t, old.db.Close())
			old.switchDirect()
			if kind != "recorded" {
				old.runFlat()
			}
			current := newNode(t)
			current.blocks(switchAt - 2)
			if kind != "new-plan" {
				current.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
			}
			current.blocks(1)
			tip := current.app.LastCommitID()
			if kind == "new-plan" {
				current.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt + 1})
			} else {
				cache := current.app.CommitMultiStore().CacheMultiStore()
				ctx := sdk.NewContext(cache, tmproto.Header{Height: switchAt, Time: current.time}, false, log.NewNopLogger())
				current.app.UpgradeKeeper.ClearUpgradePlan(ctx)
				cache.Write()
			}
			last := current.app.CommitMultiStore().Commit()
			require.Equal(t, tip.Version+1, last.Version)
			require.NotEqual(t, tip.Hash, last.Hash)
			if kind == "two-ahead" {
				last = current.app.CommitMultiStore().Commit()
			}
			require.NoError(t, current.db.Close())
			path := filepath.Join(old.dir, "application.db")
			require.NoError(t, os.Rename(path, path+".old"))
			require.NoError(t, os.Rename(filepath.Join(current.dir, "application.db"), path))
			s := newChooser(old.dir, log.NewNopLogger())
			u, err := upgrades.FlatUpgrade("nibiru-localnet-0")
			require.NoError(t, err)
			s.tip = func(int64, []byte) (int64, []byte, error) { return tip.Version, last.Hash, nil }
			flat, err := s.chooseStore(t.Context(), 0, nil, u, nil)
			require.Error(t, err)
			require.False(t, flat)
			require.EqualValues(t, 3, old.importedAt())
			s.tip = func(int64, []byte) (int64, []byte, error) { return tip.Version, tip.Hash, nil }
			flat, err = s.chooseStore(t.Context(), 0, nil, u, nil)
			if kind == "two-ahead" {
				require.ErrorContains(t, err, "IAVL ends at")
				require.False(t, flat)
				require.EqualValues(t, 3, old.importedAt())
				return
			}
			require.NoError(t, err)
			require.True(t, flat)
			want := tip.Version
			if kind == "new-plan" {
				want = last.Version
			}
			require.Equal(t, want, old.importedAt())
			old.openDB()
			source, err := openSource(old.db, log.NewNopLogger())
			require.NoError(t, err)
			require.Equal(t, last, source.last)
			require.NoError(t, old.db.Close())
		})
	}
}

// The same committed plan can switch only a chain named by the binary.
func TestPublicScheduledStart(t *testing.T) {
	const chain = "nibiru-testnet-2"
	n := newNode(t)
	n.blocks(switchAt - 2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(1)
	require.NoError(t, n.db.Close())
	start := func() bool {
		flat, err := ChooseActivation(t.Context(), n.dir, chain, false, nil, func() (dbm.DB, error) {
			return dbm.NewDB("application", engine, n.dir)
		}, log.NewNopLogger(), nil)
		require.NoError(t, err)
		return flat
	}
	require.False(t, start())
	require.NoDirExists(t, filepath.Join(n.dir, "flat.db"))

	u, err := upgrades.FlatUpgrade("nibiru-localnet-0")
	require.NoError(t, err)
	require.NotNil(t, u)
	original := u.FlatStore.ChainIDs
	defer func() { u.FlatStore.ChainIDs = original }()
	u.FlatStore.ChainIDs = []string{chain}
	require.True(t, start())
	n.runFlatOn(chain)
	require.EqualValues(t, switchAt, n.height)
}
