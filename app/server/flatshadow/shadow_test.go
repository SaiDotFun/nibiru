//go:build pebbledb

package flatshadow

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// engine holds application.db in all tests that do not run in a child process.
var engine = dbm.PebbleDBBackend

// node is a full application that commits blocks through ABCI.
type node struct {
	t      *testing.T
	dir    string
	db     dbm.DB
	app    *app.NibiruApp
	height int64
	time   time.Time
	parent []byte
}

func newNode(t *testing.T) *node {
	n := &node{t: t, dir: t.TempDir(), time: time.Now().UTC()}
	n.openDB()
	n.app, _ = testapp.NewNibiruTestAppWithDB(n.db, app.GenesisState{})
	return n
}

func (n *node) openDB() {
	db, err := dbm.NewDB("application", engine, n.dir)
	require.NoError(n.t, err)
	n.db = db
}

func (n *node) restart() {
	require.NoError(n.t, n.db.Close())
	n.openDB()
	n.app = app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, sims.EmptyAppOptions{})
}

func (n *node) blocks(count int) {
	server := n.app.ABCIServer()
	for range count {
		n.height++
		// Hour-long blocks make the epoch hooks, and so mint, write too.
		n.time = n.time.Add(time.Hour)
		hash := binary.BigEndian.AppendUint64(make([]byte, 24), uint64(n.height))
		_, err := server.FinalizeBlock(n.t.Context(), &abci.RequestFinalizeBlock{
			Height: n.height, Time: n.time, Hash: hash,
			Header: &tmproto.Header{
				Height: n.height, Time: n.time, AppHash: n.app.LastCommitID().Hash,
				LastBlockId: tmproto.BlockID{Hash: n.parent},
			},
		})
		require.NoError(n.t, err)
		_, err = server.Commit(n.t.Context(), &abci.RequestCommit{})
		require.NoError(n.t, err)
		n.parent = hash
	}
}

func (n *node) start() *Shadow {
	s, err := Start(n.app, n.db, n.dir, switchAt, log.NewNopLogger())
	require.NoError(n.t, err)
	return s
}

// stopCaughtUp waits for the copy to reach the node's height, stops it, and
// compares every record of every store with IAVL.
func (n *node) stopCaughtUp(s *Shadow) {
	n.t.Helper()
	for end := time.Now().Add(3 * time.Minute); s.Height() != n.height; time.Sleep(10 * time.Millisecond) { // -race is slow
		require.NoError(n.t, s.guard.Err(), "the copy stopped at height %d", s.Height())
		if time.Now().After(end) {
			stacks := make([]byte, 1<<20)
			stacks = stacks[:runtime.Stack(stacks, true)]
			require.FailNow(n.t, "the copy hangs", "at height %d, the node is at %d\n%s", s.Height(), n.height, stacks)
		}
	}
	require.NoError(n.t, s.Stop())

	db, raw, err := s.openFlat()
	require.NoError(n.t, err)
	defer db.Close()
	reader, err := history.NewReader(raw, n.height)
	require.NoError(n.t, err)
	defer reader.Close()
	total := 0
	for _, key := range s.keys {
		want := n.app.CommitMultiStore().GetCommitKVStore(key).Iterator(nil, nil)
		got, err := reader.Iterator(key.Name(), nil, nil, false)
		require.NoError(n.t, err)
		for ; want.Valid(); want.Next() {
			require.True(n.t, got.Valid(), key.Name())
			require.Equal(n.t, want.Key(), got.Key(), key.Name())
			require.Equal(n.t, want.Value(), got.Value(), key.Name())
			got.Next()
			total++
		}
		require.False(n.t, got.Valid(), key.Name())
		require.NoError(n.t, got.Error())
		require.NoError(n.t, got.Close())
		require.NoError(n.t, want.Close())
	}
	require.Greater(n.t, total, 100)
	require.NoDirExists(n.t, s.path(checkpointName))
}

func TestShadowFollowsTheApp(t *testing.T) {
	n := newNode(t)
	n.blocks(3)

	s := n.start()
	n.blocks(8)
	n.stopCaughtUp(s)

	// A clean restart continues with the same copy.
	first := n.importHeight(s)
	n.restart()
	s = n.start()
	n.blocks(4)
	n.stopCaughtUp(s)
	require.Equal(t, first, n.importHeight(s))

	// Blocks that ran without the shadow leave a gap, so the copy is rebuilt.
	n.restart()
	n.blocks(2)
	gapEnd := n.height
	s = n.start()
	n.blocks(4)
	n.stopCaughtUp(s)
	require.Greater(t, n.importHeight(s), gapEnd)
}

// importHeight is the height the copy started from.
func (n *node) importHeight(s *Shadow) int64 {
	db, _, err := s.openFlat()
	require.NoError(n.t, err)
	defer db.Close()
	res, err := live.Completed(db)
	require.NoError(n.t, err)
	require.NotNil(n.t, res)
	return res.Height
}

func TestShadowFromGenesis(t *testing.T) {
	n := newNode(t)
	s := n.start()
	n.blocks(5)
	n.stopCaughtUp(s)
}

// A stop at any point of the import must leave files that the next start can
// finish, although the node has moved on and pruned nothing for it.
func TestShadowResumesAnInterruptedImport(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	for _, wait := range []time.Duration{0, time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond} {
		s := n.start()
		n.blocks(2)
		time.Sleep(wait)
		require.NoError(t, s.Stop())
		n.restart()
	}
	s := n.start()
	n.blocks(2)
	n.stopCaughtUp(s)
}

// A copy that cannot be built must not disturb the node.
func TestShadowFailureLeavesTheNodeRunning(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	// A file where the copy belongs makes the import fail.
	require.NoError(t, os.WriteFile(s.path(checkpointName), []byte("x"), 0o600))
	n.blocks(3)
	<-s.done
	n.blocks(3)
	require.NoError(t, s.Stop())
	require.EqualValues(t, 8, n.app.LastBlockHeight())
}

func TestShadowRefusesOtherEngines(t *testing.T) {
	_, err := Start(&app.NibiruApp{}, dbm.NewMemDB(), t.TempDir(), 0, log.NewNopLogger())
	require.ErrorContains(t, err, "on Pebble or GoLevelDB")
}

// A GoLevelDB node needs no conversion to copy its state, to compare the copy
// and to switch.
func TestOnGoLevelDB(t *testing.T) {
	engine = dbm.GoLevelDBBackend
	t.Cleanup(func() { engine = dbm.PebbleDBBackend })
	t.Run("follow", TestShadowFollowsTheApp)
	t.Run("stop during imports", TestShadowResumesAnInterruptedImport)
	t.Run("unfinished import", testUnfinishedImport)
	t.Run("compare once and switch", TestCompareOnce)
	t.Run("find a wrong copy", TestCompareWhileFollowing)
	t.Run("compare at the switch", TestCompareAtTheSwitch)
	t.Run("fresh copy after a difference", TestFreshCopyAfterADifference)
}

// An import whose snapshot is gone starts again at the node's height.
func testUnfinishedImport(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	reached, release := holdAt(t, "importing")
	defer release()
	s := n.start()
	n.blocks(1)
	<-reached
	n.blocks(2)
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	time.Sleep(50 * time.Millisecond)
	release()
	require.NoError(t, <-stopped)

	n.restart()
	restartedAt := n.height
	s = n.start()
	_, _, ok := s.journal.Range()
	require.False(t, ok, "blocks before the new import must not pile up")
	n.blocks(2)
	n.stopCaughtUp(s)
	require.GreaterOrEqual(t, n.importHeight(s), restartedAt)
}

// openMain opens dir as the application's own store and returns its height.
func openMain(t *testing.T, dir string, stateSync bool) int64 {
	db, err := OpenStore(dir, stateSync, log.NewNopLogger())
	require.NoError(t, err)
	option, err := StoreOption(db, log.NewNopLogger())
	require.NoError(t, err)
	flatApp := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, option)
	closeStore, err := CloseStore(flatApp)
	require.NoError(t, err)
	height := flatApp.LastBlockHeight()
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
	return height
}

func TestOpenAnImportAsTheMainStore(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	_, err := CloseStore(n.app)
	require.ErrorContains(t, err, "did not select the flat store")

	dir := t.TempDir()
	db, _, err := (&Shadow{dataDir: dir}).openFlat()
	require.NoError(t, err)
	_, err = live.Import(t.Context(), n.db, db, live.Options{})
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = OpenStore(dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "import it first")
	// State sync must not hide an import that was not adopted.
	db, err = OpenStore(dir, true, log.NewNopLogger())
	require.NoError(t, err)
	store := multi.NewStore(db.(pebbleBacked).DB(), log.NewNopLogger())
	require.ErrorContains(t, store.LoadLatestVersion(), "finish the import first")
	require.NoError(t, store.Close())
	require.NoError(t, db.Close())

	db, raw, err := (&Shadow{dataDir: dir}).openFlat()
	require.NoError(t, err)
	_, err = multi.Adopt(raw, n.height, n.time)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.Equal(t, n.height, openMain(t, dir, false))
	require.Equal(t, n.height, openMain(t, dir, true))
}

// A live copy past its import would report a flat hash one height too early.
func TestTheMainStoreRefusesACopyThatFollowed(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	s := n.start()
	n.blocks(1)
	require.Eventually(t, func() bool { return s.Height() > 0 }, time.Minute, 10*time.Millisecond)
	n.blocks(2) // after the import
	n.stopCaughtUp(s)
	require.Less(t, n.importHeight(s), n.height)
	_, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "past its import")
	owned, err := s.owned()
	require.NoError(t, err)
	require.True(t, owned, "a refused copy still belongs to the shadow")

	// A node that switched at the import height has no mark, and restarts.
	require.NoError(t, os.Remove(filepath.Join(n.dir, ownedFile)))
	require.Equal(t, n.height, openMain(t, n.dir, false))
}

// The shadow discards copies, so it must never take a node's own store for one.
func TestShadowRefusesAMainStore(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	s := n.start()
	n.blocks(1)
	require.Eventually(t, func() bool { return s.Height() > 0 }, time.Minute, 10*time.Millisecond)
	n.stopCaughtUp(s)
	require.NoError(t, s.discard())

	// The mark is still there when an offline import takes the copy's place.
	db, raw, err := s.openFlat()
	require.NoError(t, err)
	_, err = live.Import(t.Context(), n.db, db, live.Options{})
	require.NoError(t, err)
	_, err = multi.Adopt(raw, n.height, n.time)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	ownsStore := func(want bool) {
		got, err := OwnsStore(n.dir)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	ownsStore(false) // imported, but the node still runs on IAVL
	require.Equal(t, n.height, openMain(t, n.dir, false))
	ownsStore(true)

	// These blocks make the store unusable as a copy, which would discard it.
	n.restart()
	n.blocks(2)
	_, err = Start(n.app, n.db, n.dir, switchAt, log.NewNopLogger())
	require.ErrorContains(t, err, "may be this node's state")
	require.Equal(t, n.height-2, openMain(t, n.dir, false))

	// Without the flat store, application.db is still out of date, also when the
	// store is a link to a disk that is not mounted.
	require.NoError(t, os.Rename(s.path(flatName), s.path("elsewhere")))
	missing := func() {
		_, err := OwnsStore(n.dir)
		require.ErrorContains(t, err, filepath.Join(n.dir, usedFile))
		require.ErrorContains(t, err, s.path(flatName))
	}
	missing()
	require.NoError(t, os.Symlink(filepath.Join(n.dir, "not-mounted"), s.path(flatName)))
	missing()

	// Deleting the mark as well gives the flat state up.
	require.NoError(t, os.Remove(filepath.Join(n.dir, usedFile)))
	ownsStore(false)
}

func TestOnlyStateSyncStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	_, err := OpenStore(dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "no imported state")
	require.NoDirExists(t, filepath.Join(dir, "flat.db"))

	require.Zero(t, openMain(t, dir, true))
	_, err = OpenStore(dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "import it first")

	// A restore that was cut off starts over.
	db, raw, err := (&Shadow{dataDir: dir}).openFlat()
	require.NoError(t, err)
	require.NoError(t, raw.Set(flat.MetaKey("restore/unfinished"), nil, pebble.Sync))
	require.NoError(t, raw.Set([]byte{flat.NSLive, 1}, []byte("x"), pebble.Sync))
	require.NoError(t, db.Close())
	require.Zero(t, openMain(t, dir, true))
}
