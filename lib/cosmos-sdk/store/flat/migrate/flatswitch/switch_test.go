//go:build pebbledb

package flatswitch

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/capture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

const (
	importAt = 3
	switchAt = 10 // U
)

var keys = []types.StoreKey{types.NewKVStoreKey("bank"), types.NewKVStoreKey("empty"), types.NewKVStoreKey("wasm")}

// cutDisk loses everything from its n-th sync on, counted from arm(n).
type cutDisk struct {
	*vfs.MemFS
	left atomic.Int64
	cut  atomic.Bool
}

type cutFile struct {
	vfs.File
	disk *cutDisk
}

func newCutDisk(t *testing.T) *cutDisk {
	d := &cutDisk{MemFS: vfs.NewStrictMem()}
	require.NoError(t, d.MkdirAll("/flat.db", 0o755))
	root, err := d.MemFS.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	require.NoError(t, root.Close())
	return d
}

func (d *cutDisk) arm(n int64) { d.left.Store(n) }

func (d *cutDisk) beforeSync() {
	if d.left.Add(-1) == 0 {
		d.SetIgnoreSyncs(true)
		d.cut.Store(true)
	}
}

func (d *cutDisk) wrap(f vfs.File, err error) (vfs.File, error) {
	if err != nil {
		return nil, err
	}
	return cutFile{f, d}, nil
}

func (d *cutDisk) Create(name string) (vfs.File, error)  { return d.wrap(d.MemFS.Create(name)) }
func (d *cutDisk) OpenDir(name string) (vfs.File, error) { return d.wrap(d.MemFS.OpenDir(name)) }
func (d *cutDisk) ReuseForWrite(old, name string) (vfs.File, error) {
	return d.wrap(d.MemFS.ReuseForWrite(old, name))
}

func (f cutFile) Sync() error     { f.disk.beforeSync(); return f.File.Sync() }
func (f cutFile) SyncData() error { f.disk.beforeSync(); return f.File.SyncData() }
func (f cutFile) SyncTo(length int64) (bool, error) {
	f.disk.beforeSync()
	return f.File.SyncTo(length)
}

func newApp(t *testing.T, db dbm.DB, options ...func(*baseapp.BaseApp)) *baseapp.BaseApp {
	t.Helper()
	app := baseapp.NewBaseApp("switch", log.NewNopLogger(), db, nil, options...)
	app.MountStores(keys...)
	require.NoError(t, app.LoadLatestVersion())
	return app
}

func blockHash(height int64) []byte {
	if height == 0 {
		return nil
	}
	return binary.BigEndian.AppendUint64(make([]byte, 24), uint64(height))
}

// runBlock runs the next block. Its writes depend on the height and on the
// state before it, so a store with a wrong state goes on to differ.
func runBlock(app *baseapp.BaseApp) {
	last := app.LastCommitID()
	h := last.Version + 1
	header := tmproto.Header{
		Height: h, Time: time.Unix(h, 0).UTC(), AppHash: last.Hash,
		LastBlockId: tmproto.BlockID{Hash: blockHash(h - 1)},
	}
	app.BeginBlock(sdk.RequestBeginBlock{Header: header, Hash: blockHash(h)})
	ctx := app.NewContext(false, header)
	rng := rand.New(rand.NewSource(h))
	for _, key := range []types.StoreKey{keys[0], keys[2]} {
		store := ctx.KVStore(key)
		for range 12 {
			k := []byte{0, byte(rng.Intn(16))}
			switch rng.Intn(4) {
			case 0:
				store.Delete(k)
			case 1:
				store.Set(k, []byte{})
			default:
				old := store.Get(k)
				store.Set(k, append([]byte{byte(h)}, old[:min(len(old), 20)]...))
			}
		}
	}
	app.Commit()
}

// node is a node across restarts. IAVL is durable at every commit.
type node struct {
	t       *testing.T
	iavl    dbm.DB
	disk    *cutDisk // nil on a real disk
	fs      vfs.FS
	dir     string
	flat    *dbm.PebbleDB
	journal *journal.Journal
}

func (n *node) open() {
	n.t.Helper()
	var err error
	n.flat, err = dbm.NewPebbleDBWithOpts("flat", n.dir, &pebble.Options{FS: n.fs})
	require.NoError(n.t, err)
	n.journal, err = journal.Open(filepath.Join(n.dir, "journal"), &pebble.Options{FS: n.fs})
	require.NoError(n.t, err)
}

func (n *node) close() {
	n.t.Helper()
	require.NoError(n.t, n.journal.Close())
	require.NoError(n.t, n.flat.Close())
}

func (n *node) powerCut() {
	n.t.Helper()
	n.disk.SetIgnoreSyncs(true)
	n.close()
	n.disk.ResetToSyncedState()
	n.disk.SetIgnoreSyncs(false)
	n.disk.cut.Store(false)
	n.disk.arm(0)
	n.open()
}

func (n *node) store() *multi.Store {
	n.t.Helper()
	store := multi.NewStore(n.flat.DB(), log.NewNopLogger())
	for _, key := range keys {
		store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	require.NoError(n.t, store.LoadLatestVersion())
	return store
}

func (n *node) importAndAdopt(source Source, height int64) {
	n.t.Helper()
	_, err := live.Import(context.Background(), n.iavl, n.flat, live.Options{Height: height})
	require.NoError(n.t, err)
	info, err := source.GetCommitInfo(height)
	require.NoError(n.t, err)
	_, err = multi.Adopt(n.flat.DB(), height, info.Timestamp)
	require.NoError(n.t, err)
}

func (n *node) imported() types.CommitID {
	n.t.Helper()
	done, err := live.Completed(n.flat)
	require.NoError(n.t, err)
	require.NotNil(n.t, done)
	return types.CommitID{Version: done.Height, Hash: done.AppHash}
}

func (n *node) finish(app *baseapp.BaseApp) error { return n.finishWith(app, nil) }

func (n *node) finishWith(app *baseapp.BaseApp, check func(context.Context, int64) error) error {
	n.t.Helper()
	store := n.store()
	defer store.Close()
	return Finish(context.Background(), Copy{
		DB: n.flat.DB(), Store: store, Journal: n.journal, Keys: keys, Imported: n.imported(), Check: check,
	}, app.CommitMultiStore(), switchAt)
}

// newStoppedNode runs IAVL to U-1 behind the gate. The copy was imported at
// height 3 and has followed the node to height 6.
func newStoppedNode(t *testing.T) (*node, *baseapp.BaseApp) {
	t.Helper()
	disk := newCutDisk(t)
	return runToSwitch(&node{t: t, iavl: dbm.NewMemDB(), disk: disk, fs: disk, dir: "/"})
}

func runToSwitch(n *node) (*node, *baseapp.BaseApp) {
	t := n.t
	t.Helper()
	n.open()
	app := newApp(t, n.iavl)
	require.NoError(t, capture.Attach(app, n.journal))
	stops := 0
	AttachGate(app, switchAt, func() { stops++ })
	for app.LastBlockHeight() < switchAt-1 {
		require.Zero(t, stops)
		runBlock(app)
		switch app.LastBlockHeight() {
		case importAt:
			n.importAndAdopt(app.CommitMultiStore(), importAt)
		case 6:
			store := n.store()
			_, err := journal.NewReplayer(n.journal, store, keys, n.imported()).CatchUp(context.Background())
			require.NoError(t, err)
			require.NoError(t, store.Close())
		}
	}
	require.Equal(t, 1, stops)
	require.NoError(t, n.journal.Err())
	return n, app
}

func (n *node) side(app *baseapp.BaseApp) Side {
	n.t.Helper()
	recorded, err := Recorded(n.flat.DB())
	require.NoError(n.t, err)
	side, err := Choose(recorded, switchAt, app.LastBlockHeight())
	require.NoError(n.t, err)
	return side
}

// flatApp starts the app on the flat store.
func (n *node) flatApp() (*baseapp.BaseApp, *multi.Store) {
	n.t.Helper()
	store := multi.NewStore(n.flat.DB(), log.NewNopLogger())
	return newApp(n.t, n.flat, func(app *baseapp.BaseApp) { app.SetCMS(store) }), store
}

func dump(store types.MultiStore) (out []string) {
	for _, key := range keys {
		it := store.GetKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, fmt.Sprintf("%s/%X=%X", key.Name(), it.Key(), it.Value()))
		}
		it.Close()
	}
	return out
}

// reference is a node that stayed on IAVL.
func reference(t *testing.T, height int64) *baseapp.BaseApp {
	app := newApp(t, dbm.NewMemDB())
	for app.LastBlockHeight() < height {
		runBlock(app)
	}
	return app
}

// TestPowerCutAnywhere cuts the power at every sync from the start of Finish
// through the first flat block. The node must come back on one side each time,
// and end with the same state as a node that never switched.
func TestPowerCutAnywhere(t *testing.T) {
	const tip = switchAt + 3
	want := reference(t, tip)
	seen := map[Side]int{}
	for cutAt := int64(1); ; cutAt++ {
		n, iavl := newStoppedNode(t)
		n.disk.arm(cutAt)
		require.NoError(t, n.finish(iavl))
		app, store := n.flatApp()
		runBlock(app)
		require.NoError(t, store.Close())
		cut := n.disk.cut.Load()
		n.powerCut()

		side := n.side(iavl)
		seen[side]++
		if side == Pending {
			require.True(t, cut)
			require.NoError(t, n.finish(iavl))
			require.Equal(t, Flat, n.side(iavl))
		}
		require.NoError(t, n.finish(iavl), "a finished switch is left alone")

		// Before U commits, the app reports U-1 with the hash that header U has.
		app, store = n.flatApp()
		info := app.Info(abci.RequestInfo{})
		if info.LastBlockHeight == switchAt-1 {
			require.Equal(t, iavl.LastCommitID().Hash, info.LastBlockAppHash, "cut at sync %d", cutAt)
		} else {
			require.EqualValues(t, switchAt, info.LastBlockHeight, "cut at sync %d", cutAt)
		}
		for app.LastBlockHeight() < tip {
			runBlock(app)
		}
		for h := int64(switchAt - 1); h <= tip; h++ {
			a, err := want.CommitMultiStore().CacheMultiStoreWithVersion(h)
			require.NoError(t, err)
			b, err := app.CommitMultiStore().CacheMultiStoreWithVersion(h)
			require.NoError(t, err)
			require.Equal(t, dump(a), dump(b), "cut at sync %d, height %d", cutAt, h)
		}
		require.EqualValues(t, switchAt-1, iavl.LastBlockHeight())
		require.NoError(t, store.Close())
		n.close()
		if !cut {
			break
		}
	}
	t.Logf("sides after the cut: %d pending, %d flat", seen[Pending], seen[Flat])
	require.Positive(t, seen[Pending])
	require.Positive(t, seen[Flat])
}

func TestARefusalAlsoAsksForTheStop(t *testing.T) {
	stops := 0
	app := newApp(t, dbm.NewMemDB())
	AttachGate(app, 1, func() { stops++ })
	require.Panics(t, func() { runBlock(app) })
	require.Panics(t, func() { runBlock(app) })
	require.Equal(t, 1, stops)
}

// The gate must hold even if nothing acts on the stop request.
func TestGateRefusesTheSwitchHeight(t *testing.T) {
	n, app := newStoppedNode(t)
	defer n.close()
	before := app.LastCommitID()
	require.Panics(t, func() { runBlock(app) })
	restarted := newApp(t, n.iavl)
	require.Equal(t, before, restarted.LastCommitID())
	require.NoError(t, n.finish(restarted))
}

// A copy that lacks a block is refused, and an import of the stopped store
// takes its place, whatever is left in the journal.
func TestUnusableCopyIsRebuilt(t *testing.T) {
	for name, damage := range map[string]func(*node){
		"journal stopped early": func(n *node) {
			// As after a failed capture: the last entry is missing for good.
			require.NoError(n.t, n.journal.Close())
			db, err := pebble.Open("/journal", &pebble.Options{FS: n.disk})
			require.NoError(n.t, err)
			it, err := db.NewIter(nil)
			require.NoError(n.t, err)
			require.True(n.t, it.Last())
			require.NoError(n.t, db.Delete(it.Key(), pebble.Sync))
			require.NoError(n.t, it.Close())
			require.NoError(n.t, db.Close())
			n.journal, err = journal.Open("/journal", &pebble.Options{FS: n.disk})
			require.NoError(n.t, err)
		},
		"no journal": func(n *node) { require.NoError(n.t, n.journal.Reset()) },
		"altered record": func(n *node) {
			require.NoError(n.t, n.flat.SetSync(flat.LiveKey("wasm", []byte("extra")), []byte("x")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			n, iavl := newStoppedNode(t)
			damage(n)
			require.ErrorIs(t, n.finish(iavl), ErrNotReady)
			require.Equal(t, Pending, n.side(iavl), "the node still belongs to IAVL")

			n.close()
			require.NoError(t, n.disk.RemoveAll("/flat.db"))
			require.NoError(t, n.disk.MkdirAll("/flat.db", 0o755))
			n.open()
			n.importAndAdopt(iavl.CommitMultiStore(), switchAt-1)
			require.NoError(t, n.finish(iavl))
			app, store := n.flatApp()
			require.Equal(t, iavl.LastCommitID(), app.LastCommitID())
			runBlock(app)
			require.Equal(t, dump(reference(t, switchAt).CommitMultiStore()), dump(app.CommitMultiStore()))
			require.NoError(t, store.Close())
			n.close()
		})
	}
}

// Finish must be durable when it returns: the caller may then delete IAVL.
func TestFinishIsDurable(t *testing.T) {
	n, iavl := newStoppedNode(t)
	require.NoError(t, n.finish(iavl))
	n.powerCut()
	defer n.close()
	require.Equal(t, Flat, n.side(iavl))
}

// The caller's check sees the complete copy before the switch writes anything.
// Finish returns its error unchanged, also one that Finish itself would answer
// with a new import.
func TestCallersCheck(t *testing.T) {
	n, iavl := newStoppedNode(t)
	defer n.close()
	handedOver := func() bool {
		ok, err := n.flat.Has(multi.SourceKey())
		require.NoError(t, err)
		return ok
	}
	before := handedOver()
	different := fmt.Errorf("block 7 differs: %w", flat.ErrCorrupt)
	calls := 0
	for _, result := range []error{different, nil} {
		err := n.finishWith(iavl, func(_ context.Context, height int64) error {
			calls++
			require.EqualValues(t, switchAt-1, height)
			require.Equal(t, before, handedOver())
			store := n.store()
			defer store.Close()
			require.EqualValues(t, height, store.LastCommitID().Version)
			require.Equal(t, dump(iavl.CommitMultiStore()), dump(store))
			return result
		})
		require.Equal(t, result, err)
		if result != nil {
			require.Equal(t, Pending, n.side(iavl))
			require.Equal(t, before, handedOver())
		}
	}
	require.Equal(t, 2, calls)
	require.Equal(t, Flat, n.side(iavl))
	require.NoError(t, n.finishWith(iavl, func(context.Context, int64) error {
		t.Error("asked after the switch")
		return nil
	}))
}

// Without a mark, Finish compares the records with the last commit info too. A
// store that loaded before the damage does not notice it.
func TestDamagedCommitInfo(t *testing.T) {
	n, iavl := newStoppedNode(t)
	defer n.close()
	store := n.store()
	_, err := journal.NewReplayer(n.journal, store, keys, n.imported()).CatchUp(context.Background())
	require.NoError(t, err)
	require.NoError(t, store.Close())

	store = n.store()
	defer store.Close()
	info, err := store.GetCommitInfo(switchAt - 1)
	require.NoError(t, err)
	info.StoreInfos[0].CommitId.Hash[0] ^= 1
	raw, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, n.flat.SetSync(history.CommitInfoKey(switchAt-1), raw))

	require.ErrorIs(t, Finish(context.Background(), Copy{
		DB: n.flat.DB(), Store: store, Journal: n.journal, Keys: keys, Imported: n.imported(),
	}, iavl.CommitMultiStore(), switchAt), ErrNotReady)
	require.Equal(t, Pending, n.side(iavl))
}

// Check while following leaves Finish only the blocks after it, and Finish
// refuses a block whose records do not match.
func TestCheckWhileFollowing(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged=%v", damaged), func(t *testing.T) {
			// verify.Checkpoint needs a real disk.
			dir := t.TempDir()
			n, iavl := runToSwitch(&node{t: t, iavl: dbm.NewMemDB(), fs: vfs.Default, dir: dir})
			defer n.close()
			height, err := Check(context.Background(), n.flat.DB(), dir, 2)
			require.NoError(t, err)
			require.EqualValues(t, 6, height)

			store := n.store()
			_, err = journal.NewReplayer(n.journal, store, keys, n.imported()).CatchUp(context.Background())
			require.NoError(t, err)
			require.NoError(t, store.Close())
			if !damaged {
				require.NoError(t, n.finish(iavl))
				require.Equal(t, Flat, n.side(iavl))
				return
			}
			changed := n.lastChange()
			require.NoError(t, n.flat.SetSync(changed, []byte("damaged")))
			require.ErrorIs(t, n.finish(iavl), ErrNotReady)
			require.Equal(t, Pending, n.side(iavl))
		})
	}
}

// lastChange is the live key of a record that block U-1 left in the copy.
func (n *node) lastChange() []byte {
	n.t.Helper()
	entry, err := n.journal.At(switchAt - 1)
	require.NoError(n.t, err)
	for _, store := range entry.Stores {
		for _, write := range store.Writes {
			if write.New.Present {
				return flat.LiveKey(store.Store, write.Key)
			}
		}
	}
	n.t.Fatal("the last block wrote nothing")
	return nil
}

func TestChoose(t *testing.T) {
	for _, tc := range []struct {
		recorded, height, source int64
		want                     Side
		fails                    bool
	}{
		{0, 0, 50, IAVL, false},
		{0, 10, 8, IAVL, false},
		{0, 10, 9, Pending, false},
		{0, 10, 10, 0, true},
		{10, 10, 9, Flat, false},
		{10, 0, 9, Flat, false},
		{10, 0, 10, 0, true},
		{10, 12, 9, 0, true},
	} {
		got, err := Choose(tc.recorded, tc.height, tc.source)
		require.Equal(t, tc.want, got, "%+v", tc)
		require.Equal(t, tc.fails, err != nil, "%+v", tc)
	}
}
