//go:build pebbledb

package flatshadow

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	flatsnapshot "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
)

// openRaw opens a flat.db that only holds release records.
func openRaw(t *testing.T, dir string) *pebble.DB {
	t.Helper()
	db, err := pebble.Open(filepath.Join(dir, "flat.db"), &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

// newOld makes an application.db with one record at path.
func newOld(t *testing.T, path string) {
	t.Helper()
	db, err := pebble.Open(path, &pebble.Options{})
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("k"), []byte("v"), pebble.Sync))
	require.NoError(t, db.Close())
}

func openOldDB(t *testing.T, dir string) *oldDB {
	t.Helper()
	db, err := OpenFrozen(dir)
	require.NoError(t, err)
	old := &oldDB{dataDir: dir, db: db}
	t.Cleanup(func() { require.NoError(t, old.Close()) })
	return old
}

func requireRecord(t *testing.T, db dbm.DB) {
	t.Helper()
	value, err := db.Get([]byte("k"))
	require.NoError(t, err)
	require.Equal(t, []byte("v"), value)
}

// files lists names and contents below dir.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)
		out[entry.Name()] = string(body)
	}
	return out
}

func TestCleanupKeepsALinkedDatabase(t *testing.T) {
	dir, disk := t.TempDir(), filepath.Join(t.TempDir(), "disk")
	newOld(t, disk)
	require.NoError(t, os.Symlink(disk, filepath.Join(dir, "application.db")))
	before := files(t, disk)
	old := openOldDB(t, dir)
	require.ErrorContains(t, old.allowDeletes(t.Context()), "its data is kept")
	require.ErrorContains(t, old.remove(t.Context(), openRaw(t, dir)), "its data is kept")
	requireRecord(t, old) // and it still serves reads
	require.Error(t, old.Set([]byte("k"), []byte("changed")), "read-only")
	require.NoError(t, old.Close())
	require.Equal(t, before, files(t, disk))
	info, err := os.Lstat(filepath.Join(dir, "application.db"))
	require.NoError(t, err)
	require.Equal(t, os.ModeSymlink, info.Mode().Type())
}

// Whatever already has the name of a released database stays, and so does
// application.db.
func TestRemoveKeepsAnExistingTarget(t *testing.T) {
	for name, create := range map[string]func(t *testing.T, path string){
		"empty directory": func(t *testing.T, path string) { require.NoError(t, os.Mkdir(path, 0o700)) },
		"file":            func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, nil, 0o600)) },
		"broken link":     func(t *testing.T, path string) { require.NoError(t, os.Symlink("missing", path)) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			raw := openRaw(t, dir)
			newOld(t, filepath.Join(dir, "application.db"))
			target := filepath.Join(dir, releasedName)
			create(t, target)
			before, err := os.Lstat(target)
			require.NoError(t, err)
			old := openOldDB(t, dir)
			require.ErrorContains(t, old.remove(t.Context(), raw), "already exists")
			requireRecord(t, old)
			gone, err := removeReleased(raw, dir)
			require.NoError(t, err)
			require.False(t, gone)
			after, err := os.Lstat(target)
			require.NoError(t, err)
			require.True(t, os.SameFile(before, after))
		})
	}
}

// Only the token that flat.db recorded proves that a directory was released.
func TestRemoveReleasedNeedsProof(t *testing.T) {
	token := func(dir string) string { return filepath.Join(dir, releasedName, tokenName) }
	for name, spoil := range map[string]func(t *testing.T, dir string, raw *pebble.DB){
		"no record": func(t *testing.T, _ string, raw *pebble.DB) {
			require.NoError(t, raw.Delete(releaseTokenKey(), pebble.Sync))
		},
		"no token": func(t *testing.T, dir string, _ *pebble.DB) { require.NoError(t, os.Remove(token(dir))) },
		"other token": func(t *testing.T, dir string, _ *pebble.DB) {
			require.NoError(t, os.WriteFile(token(dir), make([]byte, tokenSize), 0o600))
		},
		"both empty": func(t *testing.T, dir string, raw *pebble.DB) {
			require.NoError(t, raw.Set(releaseTokenKey(), nil, pebble.Sync))
			require.NoError(t, os.WriteFile(token(dir), nil, 0o600))
		},
		"linked token": func(t *testing.T, dir string, _ *pebble.DB) {
			moved := filepath.Join(dir, "token")
			require.NoError(t, os.Rename(token(dir), moved))
			require.NoError(t, os.Symlink(moved, token(dir)))
		},
		"linked directory": func(t *testing.T, dir string, _ *pebble.DB) {
			path := filepath.Join(dir, releasedName)
			moved := filepath.Join(dir, "elsewhere")
			require.NoError(t, os.Rename(path, moved))
			require.NoError(t, os.Symlink(moved, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			raw := openRaw(t, dir)
			path := filepath.Join(dir, releasedName)
			newOld(t, path)
			require.NoError(t, markReleased(raw, path))
			spoil(t, dir, raw)
			before := files(t, path)
			gone, err := removeReleased(raw, dir)
			require.NoError(t, err)
			require.False(t, gone)
			require.Equal(t, before, files(t, path))
		})
	}
}

func TestRemoveDeletesLinksNotTheirTargets(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	keep := filepath.Join(outside, "keep")
	require.NoError(t, os.WriteFile(keep, []byte("data"), 0o600))
	path := filepath.Join(dir, "application.db")
	newOld(t, path)
	require.NoError(t, os.Symlink(outside, filepath.Join(path, "dir-link")))
	require.NoError(t, os.Symlink(keep, filepath.Join(path, "file-link")))
	require.NoError(t, openOldDB(t, dir).remove(t.Context(), openRaw(t, dir)))
	require.NoDirExists(t, path)
	require.NoDirExists(t, filepath.Join(dir, releasedName))
	require.Equal(t, map[string]string{"keep": "data"}, files(t, outside))
}

// saveSnapshot writes a snapshot of two chunks through the real store.
func saveSnapshot(t *testing.T, store *snapshots.Store, height int64, format uint32) {
	t.Helper()
	chunks := make(chan io.ReadCloser, 2)
	chunks <- io.NopCloser(strings.NewReader("first"))
	chunks <- io.NopCloser(strings.NewReader("second"))
	close(chunks)
	_, err := store.Save(uint64(height), format, chunks)
	require.NoError(t, err)
}

func TestCleanupWaitsForAFlatSnapshot(t *testing.T) {
	const u = 100
	type fixture struct {
		store *snapshots.Store
		ready func() bool
	}
	open := func(t *testing.T, interval uint64) fixture {
		store, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
		require.NoError(t, err)
		gate := newSnapshotGate(snapshots.NewManager(
			store, snapshottypes.NewSnapshotOptions(interval, 2), nil, nil, log.NewNopLogger()))
		return fixture{store, func() bool {
			t.Helper()
			ready, err := gate.ready(t.Context(), u)
			require.NoError(t, err)
			return ready
		}}
	}
	t.Run("off", func(t *testing.T) {
		require.False(t, open(t, 0).ready())
		ready, err := newSnapshotGate(nil).ready(t.Context(), u)
		require.NoError(t, err)
		require.False(t, ready)
	})
	t.Run("height and format", func(t *testing.T) {
		f := open(t, 10)
		require.False(t, f.ready(), "none")
		saveSnapshot(t, f.store, u-1, flatsnapshot.Format)
		require.False(t, f.ready(), "before U")
		saveSnapshot(t, f.store, u, snapshottypes.CurrentFormat)
		require.False(t, f.ready(), "an IAVL snapshot")
		saveSnapshot(t, f.store, u, flatsnapshot.Format)
		require.True(t, f.ready())
		require.NoError(t, f.store.Delete(u, flatsnapshot.Format))
		require.False(t, f.ready(), "it is gone again")
	})
	for name, damage := range map[string]func(path string) error{
		"missing chunk": os.Remove,
		"short chunk":   func(path string) error { return os.Truncate(path, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := open(t, 10)
			saveSnapshot(t, f.store, u, flatsnapshot.Format)
			require.NoError(t, damage(f.store.PathChunk(u, flatsnapshot.Format, 1)))
			require.False(t, f.ready())
			saveSnapshot(t, f.store, u+10, flatsnapshot.Format)
			require.True(t, f.ready(), "a later one is complete")
		})
	}
	t.Run("stopped", func(t *testing.T) {
		f := open(t, 10)
		saveSnapshot(t, f.store, u, flatsnapshot.Format)
		gate := &snapshotGate{checked: map[uint64]bool{}, source: snapshots.NewManager(
			f.store, snapshottypes.NewSnapshotOptions(10, 2), nil, nil, log.NewNopLogger())}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := gate.ready(ctx, u)
		require.ErrorIs(t, err, context.Canceled)
		ready, err := gate.ready(t.Context(), u) // the stop was not taken for damage
		require.NoError(t, err)
		require.True(t, ready)
	})
}

// Every condition alone holds the cleanup back.
func TestCleanupNeedsEveryCondition(t *testing.T) {
	pending, passed := pendingComparison, comparisonPassed
	t.Cleanup(func() { pendingComparison, comparisonPassed = pending, passed })
	for _, tc := range []struct {
		name            string
		started, passed bool
		pending         int64
		interval        uint64
		saved           bool
		want            bool
	}{
		{name: "all", started: true, passed: true, interval: 10, saved: true, want: true},
		{name: "snapshots off without recovery", started: true, passed: true},
		{name: "local recovery only", started: true, passed: true, saved: true, want: true},
		{name: "before the first commit", passed: true},
		{name: "comparison pending", started: true, passed: true, pending: 99, interval: 10, saved: true},
		{name: "no receipt", started: true, interval: 10, saved: true},
		{name: "no snapshot", started: true, passed: true, interval: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pendingComparison = func(pebble.Reader) (int64, error) { return tc.pending, nil }
			comparisonPassed = func(pebble.Reader, int64, []byte) (bool, error) { return tc.passed, nil }
			var gate atomic.Pointer[snapshotGate]
			if tc.started {
				store, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
				require.NoError(t, err)
				if tc.saved {
					saveSnapshot(t, store, 100, flatsnapshot.Format)
				}
				gate.Store(newSnapshotGate(snapshots.NewManager(
					store, snapshottypes.NewSnapshotOptions(tc.interval, 2), nil, nil, log.NewNopLogger())))
			}
			var worker *historyWorker
			if tc.saved {
				worker = &historyWorker{repair: repairGate{verified: true}}
			}
			got, err := (&cleanup{store: &router.Store{}, last: 99, snapshots: &gate, worker: worker}).allowed(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// A removal that stops at any step either leaves application.db whole, or the
// next start finishes it.
func TestRemoveResumes(t *testing.T) {
	stop := new(int) // a panic value that nothing else uses
	for _, step := range []string{"release-recorded", "release-marked", "old-renamed", "old-entry-removed"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			raw := openRaw(t, dir)
			newOld(t, filepath.Join(dir, "application.db"))
			atStep = func(at string) {
				if at == step {
					panic(stop)
				}
			}
			t.Cleanup(func() { atStep = func(string) {} })
			require.PanicsWithValue(t, stop, func() { _ = openOldDB(t, dir).remove(t.Context(), raw) })
			atStep = func(string) {}

			renamed := step == "old-renamed" || step == "old-entry-removed"
			_, err := os.Lstat(filepath.Join(dir, "application.db"))
			require.Equal(t, renamed, os.IsNotExist(err))
			gone, err := removeReleased(raw, dir) // as the next start does
			require.NoError(t, err)
			require.True(t, gone)
			if !renamed {
				old := openOldDB(t, dir)
				requireRecord(t, old)
				_, err := openSource(old, log.NewNopLogger())
				require.NoError(t, err)
				require.NoError(t, old.remove(t.Context(), raw))
			}
			require.NoDirExists(t, filepath.Join(dir, "application.db"))
			require.NoDirExists(t, filepath.Join(dir, releasedName))
		})
	}
}
