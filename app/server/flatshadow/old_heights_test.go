//go:build pebbledb

package flatshadow

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

// stateAt lists every persistent record as a query at height sees it.
func (n *node) stateAt(height int64) (out []string) {
	ctx, err := n.app.CreateQueryContext(height, false)
	require.NoError(n.t, err)
	for _, key := range n.app.GetStoreKeys() {
		if _, ok := key.(*types.KVStoreKey); !ok {
			continue
		}
		it := ctx.KVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, fmt.Sprintf("%s/%X=%X", key.Name(), it.Key(), it.Value()))
		}
		require.NoError(n.t, it.Close())
	}
	slices.Sort(out) // the keys come from a map
	return out
}

// After a switch, the node's old application.db answers every older height as
// before, and nothing writes to it.
func TestOldHeightsAfterTheSwitch(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 1)
	want := make(map[int64][]string)
	for height := int64(1); height < switchAt; height++ {
		want[height] = n.stateAt(height)
	}
	require.NotEqual(t, want[1], want[switchAt-1])
	require.NoError(t, n.db.Close())
	n.switchDirect()
	files := func() string {
		tables, err := filepath.Glob(filepath.Join(n.dir, "application.db", "*"))
		require.NoError(t, err)
		return fmt.Sprint(tables)
	}
	before := files()

	open := func(old bool) (stop func()) {
		db, err := OpenStore(n.dir, false, log.NewNopLogger())
		require.NoError(t, err)
		if old {
			worker := workerFor(db)
			require.NotNil(t, worker)
			db, err = WithOldHeights(db, n.dir)
			require.NoError(t, err)
			require.Same(t, worker, workerFor(db))
			require.NotNil(t, GuardSigner(db, log.NewNopLogger()))
		}
		option, err := StoreOption(db, log.NewNopLogger())
		require.NoError(t, err)
		n.app = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, option)
		closeStore, err := CloseStore(n.app)
		require.NoError(t, err)
		return func() {
			require.NoError(t, closeStore())
			require.NoError(t, db.Close())
		}
	}

	stop := open(false)
	_, err := n.app.CreateQueryContext(1, false)
	require.Error(t, err, "flat alone does not have it")
	stop()

	for range 2 { // also after a restart
		stop = open(true)
		n.blocks(2)
		for height, state := range want {
			require.Equal(t, state, n.stateAt(height), "height %d", height)
		}
		require.Equal(t, n.app.LastBlockHeight(), n.height)
		stop()
	}
	require.Equal(t, before, files())

	require.NoError(t, os.Rename(filepath.Join(n.dir, "application.db"), filepath.Join(n.dir, "moved.db")))
	db, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.NoError(t, err)
	_, err = WithOldHeights(db, n.dir)
	require.ErrorContains(t, err, "the node's old application.db")
	require.NoDirExists(t, filepath.Join(n.dir, "application.db"))
	level, err := dbm.NewDB("application", dbm.GoLevelDBBackend, n.dir)
	require.NoError(t, err)
	require.NoError(t, level.Close())
	both, err := WithOldHeights(db, n.dir)
	require.NoError(t, err)
	require.Error(t, both.(withFrozen).frozen.Set([]byte("k"), []byte("v")))
	_, err = StoreOption(both, log.NewNopLogger())
	require.ErrorContains(t, err, "frozen store")
	require.NoError(t, both.Close())
}

func TestOldHeightsOnGoLevelDB(t *testing.T) {
	engine = dbm.GoLevelDBBackend
	t.Cleanup(func() { engine = dbm.PebbleDBBackend })
	TestOldHeightsAfterTheSwitch(t)
}

func TestOpenFrozenRejectsUnknown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.db")
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "unknown"), nil, 0600))
	_, err := OpenFrozen(dir)
	require.ErrorContains(t, err, "unrecognized database files")
}

// A Pebble checksum error reading s/latest is different from a malformed
// value returned by a healthy table. Neither may prevent flat startup.
func TestFlatWithUnreadableFrozenTable(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 1)
	want := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	n.switchDirect()
	dir := filepath.Join(n.dir, "application.db")
	require.NoError(t, os.Rename(dir, dir+".saved"))
	n.openDB()
	require.NoError(t, n.db.Set([]byte("s/m"), []byte("same block")))
	require.NoError(t, n.db.SetSync([]byte("s/latest"), []byte{8, switchAt - 1}))
	require.NoError(t, n.db.(pebbleBacked).DB().Flush())
	require.NoError(t, n.db.Close())
	files, err := filepath.Glob(filepath.Join(dir, "*.sst"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	data[0] ^= 1
	require.NoError(t, os.WriteFile(files[0], data, 0600))
	logger := log.NewNopLogger()
	for range 3 {
		db, err := OpenStore(n.dir, false, logger)
		require.NoError(t, err)
		routed, err := WithRetainedHistory(db, n.dir)
		require.NoError(t, err)
		source := routed.(withFrozen).worker.source
		frozen := retainedSource{DB: source, height: switchAt - 1}
		found, err := frozen.Has([]byte("flat/released"))
		require.NoError(t, err)
		require.False(t, found)
		_, err = frozen.Has([]byte("s/m"))
		require.True(t, pebble.IsCorruptionError(err), "got %v", err)
		_, err = source.Get([]byte("s/latest"))
		require.True(t, pebble.IsCorruptionError(err), "expected table corruption, got %v", err)
		option, err := StoreOption(routed, logger)
		require.NoError(t, err)
		a := app.NewNibiruApp(logger, routed, nil, true, sims.EmptyAppOptions{}, option)
		require.Equal(t, want, a.LastCommitID())
		closeStore, err := CloseStore(a)
		require.NoError(t, err)
		require.NoError(t, closeStore())
		require.NoError(t, routed.Close())
	}
}

func TestPendingComparisonWithUnreadableReleasedDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode 0 directory")
	}
	n := newNode(t)
	n.blocks(3)
	require.NoError(t, n.db.Close())
	n.switchDirect()
	var events bytes.Buffer
	db, err := OpenStore(n.dir, false, log.NewTMJSONLoggerNoTS(log.NewSyncWriter(&events)))
	require.NoError(t, err)
	require.NoError(t, prune.HoldComparison(db.(pebbleBacked).DB(), 3))
	path := filepath.Join(n.dir, releasedName)
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, markReleased(db.(pebbleBacked).DB(), path))
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0700)) })

	both, err := WithRetainedHistory(db, n.dir)
	require.NoError(t, err)
	require.IsType(t, withFrozen{}, both)
	require.NoError(t, both.Close())
	require.DirExists(t, path)
	require.Contains(t, events.String(), path)
}

func TestPendingComparisonNeedsSource(t *testing.T) {
	for _, fault := range []string{"missing", "cannot-open", "invalid-commit"} {
		t.Run(fault, func(t *testing.T) {
			n := newNode(t)
			n.blocks(3)
			require.NoError(t, n.db.Close())
			n.switchDirect()
			logger := log.NewNopLogger()
			db, err := OpenStore(n.dir, false, logger)
			require.NoError(t, err)
			require.NoError(t, prune.HoldComparison(db.(pebbleBacked).DB(), 3))
			require.NoError(t, db.Close())
			path := filepath.Join(n.dir, "application.db")
			if fault == "invalid-commit" {
				n.openDB()
				require.NoError(t, n.db.SetSync([]byte("s/3"), []byte{0xff}))
				require.NoError(t, n.db.Close())
			} else {
				require.NoError(t, os.Rename(path, path+".saved"))
				if fault == "cannot-open" {
					require.NoError(t, os.WriteFile(path, nil, 0600))
				}
			}
			for range 2 {
				db, err := OpenStore(n.dir, false, logger)
				require.NoError(t, err)
				both, err := WithRetainedHistory(db, n.dir)
				if fault == "invalid-commit" {
					require.NoError(t, err)
					_, err = StoreOption(both, logger)
					db = both
				}
				require.ErrorIs(t, err, ErrComparisonSource)
				require.ErrorContains(t, err, "restore this node's original application.db and restart. If that is impossible, "+joinAgain)
				require.NoError(t, db.Close())
			}
		})
	}
}
