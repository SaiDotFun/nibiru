//go:build pebbledb

package app_test

import (
	"encoding/binary"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

// The retirement and the first flat commit must occur at distinct heights.
// Keep the legacy IAVL database through the switch. The joining node receives
// the verified header and chunks from the first flat snapshot.
func TestRetirementThenFlatSwitch(t *testing.T) {
	const switchAt = 8
	home := t.TempDir()
	dir := filepath.Join(home, "data")
	logger := log.NewNopLogger()
	open := func() (dbm.DB, error) { return dbm.NewPebbleDB("application", dir) }
	db, err := open()
	require.NoError(t, err)
	source, control, h := rehearseRetirement(t, db, home)
	require.EqualValues(t, 3, h.Height)
	old := source.CommitMultiStore().(*rootmulti.Store)
	require.ErrorContains(t, old.CheckRollback(1), "store layout mismatch")
	legacy, err := old.GetCommitInfo(1)
	require.NoError(t, err)
	shadow, err := flatshadow.Start(source, db, dir, switchAt, logger)
	require.NoError(t, err)
	defer func() { _ = shadow.Stop() }()
	stops := 0
	require.NoError(t, flatshadow.AttachGate(source, switchAt, func() { stops++ }))

	// Hold the application input fixed even when the control still computes
	// IAVL hashes. Compare the entire ABCI result apart from the commitment.
	step := func(a *app.NibiruApp) *abci.ResponseFinalizeBlock {
		t.Helper()
		req := &abci.RequestFinalizeBlock{
			Height: h.Height, Time: h.Time, Header: &h,
			Hash: binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h.Height)),
		}
		r, err := a.ABCIServer().FinalizeBlock(t.Context(), req)
		require.NoError(t, err)
		_, err = a.ABCIServer().Commit(t.Context(), &abci.RequestCommit{})
		require.NoError(t, err)
		require.Equal(t, r.AppHash, a.LastCommitID().Hash)
		r.AppHash = nil
		return r
	}
	advance := func(a *app.NibiruApp) {
		h.LastBlockId.Hash = binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h.Height))
		h.Height++
		h.Time = h.Time.Add(time.Hour)
		h.AppHash = a.LastCommitID().Hash
	}
	for h.Height < switchAt-1 {
		advance(source)
		require.Equal(t, step(control), step(source))
		require.Equal(t, control.LastCommitID(), source.LastCommitID())
	}
	require.Equal(t, 1, stops)
	require.Eventually(t, func() bool { return shadow.Height() == h.Height }, time.Minute, time.Millisecond)
	require.NoError(t, shadow.Stop())
	last := source.LastCommitID()
	require.NoError(t, db.Close())
	selected, err := flatshadow.ChooseStore(t.Context(), dir, switchAt, true, open, logger)
	require.NoError(t, err)
	require.True(t, selected)

	// Check the retired state in the original database, without exposing
	// those store names to the new application's transaction paths.
	frozen, err := flatshadow.OpenFrozen(dir)
	require.NoError(t, err)
	previous := rootmulti.NewStore(frozen, logger)
	previous.SetIAVLDisableFastNode(true)
	for _, store := range legacy.StoreInfos {
		previous.MountStoreWithDB(storetypes.NewKVStoreKey(store.Name), storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, previous.LoadVersion(1))
	require.Equal(t, legacy.CommitID(), previous.LastCommitID())
	for _, name := range upgrades.Upgrade2_27_0.StoreUpgrades.Deleted {
		kv := previous.GetStoreByName(name).(storetypes.KVStore)
		if name == "feeibc" {
			require.Nil(t, kv.Get([]byte("legacy")))
			continue
		}
		require.Equal(t, []byte(name), kv.Get([]byte("legacy")))
	}
	require.NoError(t, frozen.Close())

	flat, closeFlat := openRetiredFlat(t, home, false, true)
	require.Equal(t, last, flat.LastCommitID())
	// A historical query may read the old upgrade contract without
	// bringing the retired modules back into the active application.
	before, err := flat.CreateQueryContext(1, false)
	require.NoError(t, err)
	require.Equal(t, legacy.Timestamp, before.BlockTime())
	oldVersions := flat.UpgradeKeeper.GetModuleVersionMap(before)
	oldCtx, err := flat.CreateQueryContext(2, false)
	require.NoError(t, err)
	require.EqualValues(t, 2, flat.UpgradeKeeper.GetDoneHeight(oldCtx, upgrades.Upgrade2_27_0.UpgradeName))
	retiredVersions := flat.UpgradeKeeper.GetModuleVersionMap(oldCtx)
	for _, name := range upgrades.Upgrade2_27_0.StoreUpgrades.Deleted {
		require.Contains(t, oldVersions, name)
		require.NotContains(t, retiredVersions, name)
		require.Nil(t, flat.UnsafeFindStoreKey(name), name)
	}
	advance(flat)
	require.Equal(t, step(control), step(flat))
	require.NotEqual(t, control.LastCommitID().Hash, flat.LastCommitID().Hash)
	compareRetiredState(t, control, flat, h)

	snap, err := flat.SnapshotManager().Create(uint64(h.Height))
	require.NoError(t, err)
	wire, err := snap.ToABCI()
	require.NoError(t, err)
	// Construct the joining app only after export. The IBC Wasm client
	// currently keeps the key of the last app constructed in this process.
	joinHome := t.TempDir()
	join, closeJoin := openRetiredFlat(t, joinHome, true, false)
	trusted := flat.LastCommitID()
	offer, err := join.ABCIServer().OfferSnapshot(t.Context(), &abci.RequestOfferSnapshot{Snapshot: &wire, AppHash: trusted.Hash})
	require.NoError(t, err)
	require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
	restored := func(app interface {
		CommitMultiStore() storetypes.CommitMultiStore
	}) storetypes.CommitID {
		id, err := app.CommitMultiStore().(interface {
			RestoredCommit() (storetypes.CommitID, error)
		}).RestoredCommit()
		require.NoError(t, err)
		return id
	}
	require.Zero(t, restored(join))
	onHeader := flatshadow.SnapshotHeader(join.CommitMultiStore())
	require.NotNil(t, onHeader)
	onHeader(h.Height, trusted.Hash, h.Time)
	for i := range snap.Chunks {
		chunk, err := flat.SnapshotManager().LoadChunk(snap.Height, snap.Format, i)
		require.NoError(t, err)
		applied, err := join.ABCIServer().ApplySnapshotChunk(t.Context(), &abci.RequestApplySnapshotChunk{Index: i, Chunk: chunk})
		require.NoError(t, err)
		require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, applied.Result)
	}
	require.Equal(t, trusted, join.LastCommitID())
	closeJoin()
	closeFlat()
	flat, closeFlat = openRetiredFlat(t, home, false, false)
	defer closeFlat()
	join, closeJoin = openRetiredFlat(t, joinHome, false, false)
	defer closeJoin()
	require.NoDirExists(t, filepath.Join(joinHome, "data", "application.db"))
	require.Equal(t, trusted, flat.LastCommitID())
	require.Equal(t, trusted, join.LastCommitID())
	// If BFT had not bootstrapped before the restart, state sync resumes
	// from this record instead of restoring over finished state.
	require.Equal(t, trusted, restored(join))
	require.NoError(t, flatshadow.CheckJoin(join.CommitMultiStore()))
	require.Zero(t, restored(flat), "a switched node restored nothing")
	require.ErrorContains(t, flatshadow.CheckJoin(flat.CommitMultiStore()), "flat.db already has height 8")
	queryAtSnapshot := func(height int64) {
		t.Helper()
		from, err := flat.CreateQueryContext(height, false)
		require.NoError(t, err)
		to, err := join.CreateQueryContext(height, false)
		require.NoError(t, err)
		t.Logf("query at %d: served=%v restored=%v", height, from.BlockTime(), to.BlockTime())
		require.Equal(t, queryUpgradeSnapshot(t, flat, from), queryUpgradeSnapshot(t, join, to))
		require.Equal(t, from.BlockTime(), to.BlockTime())
	}
	queryAtSnapshot(0)
	advance(flat)
	expected := step(control)
	require.Equal(t, expected, step(flat))
	require.Equal(t, expected, step(join))
	require.Equal(t, flat.LastCommitID(), join.LastCommitID())
	compareRetiredState(t, control, flat, h)
	compareRetiredState(t, control, join, h)
	queryAtSnapshot(trusted.Version)
	t.Logf("retired at 2, last IAVL=%d, snapshot=%d format=%d chunks=%d, both flat nodes at %d hash %x", last.Version, snap.Height, snap.Format, snap.Chunks, h.Height, flat.LastCommitID().Hash)
}

func openRetiredFlat(t *testing.T, home string, sync, old bool) (*app.NibiruApp, func()) {
	t.Helper()
	dir := filepath.Join(home, "data")
	logger := log.NewNopLogger()
	db, err := flatshadow.OpenStore(dir, sync, logger)
	require.NoError(t, err)
	if old {
		db, err = flatshadow.WithOldHeights(db, dir)
		require.NoError(t, err)
	}
	option, err := flatshadow.StoreOption(db, logger)
	require.NoError(t, err)
	store, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
	require.NoError(t, err)
	a := app.NewNibiruApp(logger, db, nil, true, sims.NewAppOptionsWithFlagHome(home), option, baseapp.SetSnapshot(store, snapshottypes.NewSnapshotOptions(0, 2)))
	closeStore, err := flatshadow.CloseStore(a)
	require.NoError(t, err)
	return a, func() {
		require.NoError(t, closeStore())
		require.NoError(t, db.Close())
	}
}

func compareRetiredState(t *testing.T, want, got *app.NibiruApp, h tmproto.Header) {
	t.Helper()
	original, err := want.CommitMultiStore().GetCommitInfo(h.Height)
	require.NoError(t, err)
	flat, err := got.CommitMultiStore().GetCommitInfo(h.Height)
	require.NoError(t, err)
	require.Len(t, flat.StoreInfos, len(original.StoreInfos))
	records := 0
	for i, s := range original.StoreInfos {
		require.Equal(t, s.Name, flat.StoreInfos[i].Name)
		require.NotContains(t, upgrades.Upgrade2_27_0.StoreUpgrades.Deleted, s.Name)
		left := want.CommitMultiStore().GetKVStore(want.UnsafeFindStoreKey(s.Name)).Iterator(nil, nil)
		right := got.CommitMultiStore().GetKVStore(got.UnsafeFindStoreKey(s.Name)).Iterator(nil, nil)
		for ; left.Valid(); left.Next() {
			require.True(t, right.Valid(), s.Name)
			require.Equal(t, left.Key(), right.Key(), s.Name)
			require.Equal(t, left.Value(), right.Value(), s.Name)
			right.Next()
			records++
		}
		require.False(t, right.Valid(), s.Name)
		require.NoError(t, left.Error())
		require.NoError(t, right.Error())
		require.NoError(t, left.Close())
		require.NoError(t, right.Close())
	}
	require.Equal(t, queryUpgradeSnapshot(t, want, want.NewUncachedContext(true, h)), queryUpgradeSnapshot(t, got, got.NewUncachedContext(true, h)))
	t.Logf("height %d matched %d records across %d stores", h.Height, records, len(original.StoreInfos))
}

func TestFlatStartupRejectsRetiredLayout(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		committed  bool
	}{
		{"remounted", "retired store authz is still mounted", false},
		{"unapproved deletion", "cannot drop authz without a scheduled store deletion at height 2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewNopLogger()
			db, err := dbm.NewPebbleDB("flat", t.TempDir())
			require.NoError(t, err)
			defer db.Close()
			ms := multi.NewStore(db.DB(), logger)
			ms.MountStoreWithDB(storetypes.NewKVStoreKey("authz"), storetypes.StoreTypeIAVL, nil)
			if tc.committed {
				require.NoError(t, ms.LoadLatestVersion())
				ms.Commit()
				require.NoError(t, ms.Close())
				ms = multi.NewStore(db.DB(), logger)
			}
			defer ms.Close()
			require.PanicsWithValue(t, tc.want, func() {
				app.NewNibiruApp(logger, db, nil, false, sims.NewAppOptionsWithFlagHome(t.TempDir()), func(base *baseapp.BaseApp) { base.SetCMS(ms) })
			})
		})
	}
}
