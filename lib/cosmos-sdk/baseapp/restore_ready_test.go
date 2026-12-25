package baseapp_test

import (
	"errors"
	"io"
	"math/rand"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

// The extension spans a chunk boundary. Its restore starts after the store
// has loaded and blocks on the rest of the payload until the second chunk.
type splitExtension struct {
	loaded chan struct{}
	fail   bool
}

func (splitExtension) SnapshotName() string       { return "split" }
func (splitExtension) SnapshotFormat() uint32     { return 1 }
func (splitExtension) SupportedFormats() []uint32 { return []uint32{1} }

func (splitExtension) SnapshotExtension(_ uint64, write func([]byte) error) error {
	data := make([]byte, 1<<20)
	r := rand.New(rand.NewSource(1))
	for range 11 {
		_, _ = r.Read(data)
		if err := write(data); err != nil {
			return err
		}
	}
	return nil
}

func (e splitExtension) RestoreExtension(_ uint64, _ uint32, read func() ([]byte, error)) error {
	close(e.loaded)
	for {
		_, err := read()
		if errors.Is(err, io.EOF) {
			if e.fail {
				return errors.New("failed extension")
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func TestRestoreReadiness(t *testing.T) {
	cfg := SnapshotsConfig{blocks: 2, pruningOpts: pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)}
	src := NewBaseAppSuiteWithSnapshots(t, cfg).baseApp
	m := src.SnapshotManager()
	require.NoError(t, m.RegisterExtensions(splitExtension{}))
	snap, err := m.Create(2)
	require.NoError(t, err)
	require.EqualValues(t, 2, snap.Chunks)
	wire, err := snap.ToABCI()
	require.NoError(t, err)
	cfg.blocks = 0
	for _, test := range []struct {
		name string
		fail bool
	}{{"success", false}, {"failed extension", true}} {
		t.Run(test.name, func(t *testing.T) {
			db := dbm.NewMemDB()
			dst := NewBaseAppSuiteWithSnapshots(t, cfg, func(app *baseapp.BaseApp) {
				app.SetCMS(rootmulti.NewStore(db, defaultLogger()))
			}).baseApp
			reopen := func() error {
				app := baseapp.NewBaseApp(t.Name(), defaultLogger(), db, nil)
				app.MountStores(capKey1, capKey2)
				return app.LoadLatestVersion()
			}
			loaded := make(chan struct{})
			require.NoError(t, dst.SnapshotManager().RegisterExtensions(splitExtension{loaded, test.fail}))
			offer := dst.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire})
			require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
			apply := func(i uint32) abci.ResponseApplySnapshotChunk_Result {
				chunk, err := m.LoadChunk(snap.Height, snap.Format, i)
				require.NoError(t, err)
				return dst.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Index: i, Chunk: chunk}).Result
			}
			require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, apply(0))
			select {
			case <-loaded:
			case <-time.After(15 * time.Second):
				t.Fatal("extension did not start")
			}
			require.EqualValues(t, 2, dst.LastBlockHeight())
			unavailable := func() {
				t.Helper()
				info, err := dst.ABCIServer().Info(t.Context(), &abci.RequestInfo{})
				require.NoError(t, err)
				require.Zero(t, info.LastBlockHeight)
				require.Zero(t, dst.Info(abci.RequestInfo{}).LastBlockHeight)
				require.Empty(t, info.LastBlockAppHash)
				require.Nil(t, info.NextBlockCommitWait)
				for _, height := range []int64{0, 2} {
					_, err := dst.CreateQueryContext(height, false)
					require.ErrorIs(t, err, sdkerrors.ErrInvalidHeight)
					raw := dst.Query(abci.RequestQuery{Path: "/store/" + capKey1.Name() + "/key", Data: []byte("x"), Height: height})
					require.Equal(t, sdkerrors.ErrInvalidHeight.ABCICode(), raw.Code)
				}
				require.Equal(t, sdkerrors.ErrBlockCommitPending.ABCICode(), dst.CheckTx(abci.RequestCheckTx{}).Code)
				_, _, err = dst.Simulate(nil)
				require.ErrorIs(t, err, sdkerrors.ErrBlockCommitPending)
			}
			unavailable()
			if test.fail {
				require.Equal(t, abci.ResponseApplySnapshotChunk_ABORT, apply(1))
				require.Empty(t, dst.ListSnapshots(abci.RequestListSnapshots{}).Snapshots)
				unavailable()
				require.ErrorContains(t, reopen(), "incomplete snapshot restore")
				return
			}
			require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, apply(1))
			require.NoError(t, reopen())
			info, err := dst.ABCIServer().Info(t.Context(), &abci.RequestInfo{})
			require.NoError(t, err)
			require.EqualValues(t, 2, info.LastBlockHeight)
			require.Equal(t, src.LastCommitID().Hash, info.LastBlockAppHash)
			ctx, err := dst.CreateQueryContext(0, false)
			require.NoError(t, err)
			require.EqualValues(t, 2, ctx.BlockHeight())
			require.NotEqual(t, sdkerrors.ErrBlockCommitPending.ABCICode(), dst.CheckTx(abci.RequestCheckTx{}).Code)
		})
	}
}

// An omitted extension never invokes RestoreExtension. Checks inside the
// extension alone cannot detect a missing section of a snapshot.
func TestRestoreMissingExtension(t *testing.T) {
	cfg := SnapshotsConfig{blocks: 2, pruningOpts: pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)}
	src := NewBaseAppSuiteWithSnapshots(t, cfg).baseApp.SnapshotManager()
	snap, err := src.Create(2)
	require.NoError(t, err)
	require.EqualValues(t, 1, snap.Chunks)
	wire, err := snap.ToABCI()
	require.NoError(t, err)
	chunk, err := src.LoadChunk(snap.Height, snap.Format, 0)
	require.NoError(t, err)

	cfg.blocks = 0
	dst := NewBaseAppSuiteWithSnapshots(t, cfg).baseApp
	require.NoError(t, dst.SnapshotManager().RegisterExtensions(splitExtension{loaded: make(chan struct{})}))
	offer := dst.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire})
	require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
	response := dst.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Chunk: chunk})
	require.Equal(t, abci.ResponseApplySnapshotChunk_ABORT, response.Result)
	require.Empty(t, dst.ListSnapshots(abci.RequestListSnapshots{}).Snapshots)
	require.Zero(t, dst.Info(abci.RequestInfo{}).LastBlockHeight)
}

// A node can stop after the app restored a snapshot and before consensus saved
// its state. State sync then offers a snapshot again on the next start.
func TestOfferAfterFinishedRestore(t *testing.T) {
	cfg := SnapshotsConfig{blocks: 2, pruningOpts: pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)}
	src := NewBaseAppSuiteWithSnapshots(t, cfg).baseApp
	snap, err := src.SnapshotManager().Create(2)
	require.NoError(t, err)
	require.EqualValues(t, 1, snap.Chunks)
	wire, err := snap.ToABCI()
	require.NoError(t, err)
	chunk, err := src.SnapshotManager().LoadChunk(snap.Height, snap.Format, 0)
	require.NoError(t, err)

	db := dbm.NewMemDB()
	start := func() *baseapp.BaseApp {
		snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
		require.NoError(t, err)
		app := baseapp.NewBaseApp(t.Name(), defaultLogger(), db, nil,
			baseapp.SetSnapshot(snapshotStore, snapshottypes.NewSnapshotOptions(0, 0)))
		app.MountStores(capKey1, capKey2)
		require.NoError(t, app.LoadLatestVersion())
		return app
	}
	app := start()
	offer := app.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire})
	require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
	response := app.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Chunk: chunk})
	require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, response.Result)

	app = start()
	for range 2 {
		offer = app.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire})
		require.Equal(t, abci.ResponseOfferSnapshot_ABORT, offer.Result)
		info, err := app.ABCIServer().Info(t.Context(), &abci.RequestInfo{})
		require.NoError(t, err)
		require.EqualValues(t, 2, info.LastBlockHeight)
		require.Equal(t, src.LastCommitID().Hash, info.LastBlockAppHash)
		ctx, err := app.CreateQueryContext(0, false)
		require.NoError(t, err)
		require.EqualValues(t, 2, ctx.BlockHeight())
	}
}

// IAVL snapshot chunks carry no timestamp. The embedded BFT node supplies
// the verified block time and successor app hash before applying chunks.
func TestRestoreVerifiedBlockTime(t *testing.T) {
	cfg := SnapshotsConfig{blocks: 2, pruningOpts: pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)}
	src := NewBaseAppSuiteWithSnapshots(t, cfg).baseApp
	snap, err := src.SnapshotManager().Create(2)
	require.NoError(t, err)
	require.EqualValues(t, 1, snap.Chunks)
	wire, err := snap.ToABCI()
	require.NoError(t, err)
	chunk, err := src.SnapshotManager().LoadChunk(snap.Height, snap.Format, 0)
	require.NoError(t, err)

	stamp := time.Unix(1_700_000_000, 42).UTC()
	hash := src.LastCommitID().Hash
	cfg.blocks = 0
	for _, tc := range []struct {
		name   string
		height int64
		hash   []byte
		stamp  time.Time
		ok     bool
	}{
		{"verified", 2, hash, stamp, true},
		{"wrong height", 1, hash, stamp, false},
		{"wrong hash", 2, []byte("other"), stamp, false},
		{"empty time", 2, hash, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dbm.NewMemDB()
			store := rootmulti.NewStore(db, defaultLogger())
			dst := NewBaseAppSuiteWithSnapshots(t, cfg, func(app *baseapp.BaseApp) {
				app.SetCMS(store)
			}).baseApp
			offer := dst.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire, AppHash: hash})
			require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
			store.SetSnapshotHeader(tc.height, tc.hash, tc.stamp)
			response := dst.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Chunk: chunk})
			if !tc.ok {
				require.Equal(t, abci.ResponseApplySnapshotChunk_ABORT, response.Result)
				require.Zero(t, dst.Info(abci.RequestInfo{}).LastBlockHeight)
				return
			}
			require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, response.Result)
			reopened := baseapp.NewBaseApp(t.Name(), defaultLogger(), db, nil)
			reopened.MountStores(capKey1, capKey2)
			require.NoError(t, reopened.LoadLatestVersion())
			for _, app := range []*baseapp.BaseApp{dst, reopened} {
				ctx, err := app.CreateQueryContext(0, false)
				require.NoError(t, err)
				require.Equal(t, stamp, ctx.BlockTime())
				require.Equal(t, hash, app.LastCommitID().Hash)
			}
		})
	}
}
