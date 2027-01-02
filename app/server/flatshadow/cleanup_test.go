//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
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

// Every condition alone holds the cleanup back.
func TestCleanupNeedsEveryCondition(t *testing.T) {
	pending, passed := pendingComparison, comparisonPassed
	t.Cleanup(func() { pendingComparison, comparisonPassed = pending, passed })
	for _, tc := range []struct {
		name         string
		passed, want bool
		pending      int64
	}{
		{name: "comparison passed", passed: true, want: true},
		{name: "comparison pending", passed: true, pending: 99},
		{name: "no receipt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pendingComparison = func(pebble.Reader) (int64, error) { return tc.pending, nil }
			comparisonPassed = func(pebble.Reader, int64, []byte) (bool, error) { return tc.passed, nil }
			got, err := (&cleanup{last: 99, worker: &historyWorker{}}).compared()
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

// Take the file lock between closing the reader and opening the writer.
type lockOnClose struct {
	dbm.DB
	path string
	lock *pebble.DB
}

func (db *lockOnClose) Close() error {
	if err := db.DB.Close(); err != nil {
		return err
	}
	var err error
	db.lock, err = pebble.Open(db.path, &pebble.Options{ErrorIfNotExists: true})
	return err
}

func TestRetryWritableAfterLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.db")
	newOld(t, path)
	old := openOldDB(t, dir)
	holder := &lockOnClose{DB: old.db, path: path}
	old.db = holder
	require.Error(t, old.reopenWritable(t.Context()))
	require.NotNil(t, holder.lock)
	s := &historyStore{db: withFrozen{database: dbm.NewMemDB(), frozen: old, worker: &historyWorker{source: old}}, logger: log.NewNopLogger()}
	attempts := 0
	retryHistory(t.Context(), s.logger, func(ctx context.Context) error {
		attempts++
		err := s.run(ctx)
		if attempts == 1 {
			require.Error(t, err)
			require.NoError(t, holder.lock.Close())
			return err
		}
		// The test database has no activation, but its source is readable again.
		require.ErrorContains(t, err, "expected durable activation")
		return nil
	}, time.Millisecond)
	require.Equal(t, 2, attempts)
	requireRecord(t, old)
	require.NoError(t, old.Close())
	require.ErrorIs(t, old.reopenWritable(t.Context()), errOldClosed)
}

type failedClose struct{ dbm.DB }

func (d failedClose) Close() error {
	if err := d.DB.Close(); err != nil {
		return err
	}
	return os.ErrClosed
}

func TestRetryWritableAfterCloseError(t *testing.T) {
	dir := t.TempDir()
	newOld(t, filepath.Join(dir, "application.db"))
	old := openOldDB(t, dir)
	old.db = failedClose{old.db}
	require.ErrorIs(t, old.reopenWritable(t.Context()), os.ErrClosed)
	require.NoError(t, old.reopenWritable(t.Context()))
	requireRecord(t, old)
	require.NoError(t, old.Close())
}

func TestCleanupFinishesWithoutRemovingLinkedHistory(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	last := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	dir := t.TempDir()
	link := filepath.Join(dir, "application.db")
	require.NoError(t, os.Symlink(filepath.Join(n.dir, "application.db"), link))
	old := openOldDB(t, dir)
	w := newHistoryWorker(dir)
	w.source = old
	s := historyStore{Store: &router.Store{}, db: withFrozen{raw: openRaw(t, dir), frozen: old, worker: w}, logger: log.NewNopLogger()}
	c, err := s.newCleanup(last.Version, nil)
	require.NoError(t, err)
	require.True(t, c.linked)
	require.NoError(t, c.finish(t.Context()))
	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.Equal(t, os.ModeSymlink, info.Mode().Type())
	source, err := openSource(old, s.logger)
	require.NoError(t, err)
	require.Equal(t, last, source.last)
}

func TestWaitForLiveCheck(t *testing.T) {
	w := newHistoryWorker(t.TempDir())
	db := withFrozen{worker: w}
	require.NoError(t, WaitForLiveCheck(t.Context(), db))
	w.liveDone = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, WaitForLiveCheck(ctx, db), context.Canceled)
	close(w.liveDone)
	require.NoError(t, WaitForLiveCheck(t.Context(), db))
	w.reject(flat.ErrCorrupt)
	require.ErrorIs(t, WaitForLiveCheck(t.Context(), db), flat.ErrCorrupt)
}

func TestMixedTableNeedsLiveCheck(t *testing.T) {
	dir := t.TempDir()
	db := openRaw(t, dir)
	for _, ns := range []byte{flat.NSHistory, flat.NSLive} {
		require.NoError(t, db.Set([]byte{ns, 1}, []byte("value"), nil))
	}
	require.NoError(t, db.Flush())
	levels, err := db.SSTables()
	require.NoError(t, err)
	files := historyOnly(levels)
	require.Len(t, files, 1)
	for name, deferred := range files {
		require.False(t, deferred)
		n, err := readTable(t.Context(), filepath.Join(dir, "flat.db", name), nil)
		require.NoError(t, err)
		require.Positive(t, n)
	}
}

// A fresh import after retirement cannot backfill past the missing range.
// The archive still needs its earlier IAVL state.
func TestCleanupReportsHistoryGapOnce(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			ctx := t.Context()
			logger := log.NewNopLogger()
			dir := t.TempDir()
			db, err := dbm.NewDB("application", backend, dir)
			require.NoError(t, err)
			old := &oldDB{db: db, dataDir: dir}
			defer old.Close()
			bank := types.NewKVStoreKey("bank")
			source := rootmulti.NewStore(db, logger)
			source.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
			source.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
			require.NoError(t, source.LoadLatestVersion())
			for h := 1; h <= 51; h++ {
				source.GetKVStore(bank).Set([]byte("key"), []byte{byte(h)})
				source.Commit()
			}
			require.NoError(t, router.RecordSourceRetirement(db, 1))
			require.NoError(t, (iavlprune.Releaser{DB: db}).Between(ctx, 1, 51))

			dst, err := dbm.NewPebbleDB("flat", dir)
			require.NoError(t, err)
			defer dst.Close()
			raw := dst.DB()
			res, err := live.Import(ctx, db, dst, live.Options{})
			require.NoError(t, err)
			_, err = multi.Adopt(raw, res.Height, res.Timestamp)
			require.NoError(t, err)
			require.NoError(t, prune.HoldComparison(raw, 51))
			hash, counts, err := live.Audit(ctx, db, raw, 51)
			require.NoError(t, err)
			require.NoError(t, prune.FinishComparison(raw, 51, hash, counts))
			require.ErrorIs(t, backfill.Run(ctx, backfill.Config{Dest: raw, Source: db, Workers: 1, VerifyBeforePublish: true}), backfill.ErrSourcePruned)
			store, err := router.NewStore(multi.NewStore(raw, logger), raw, old, logger)
			require.NoError(t, err)
			defer store.Close()
			store.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
			require.NoError(t, store.LoadLatestVersion())
			for _, h := range []int64{1, 51} {
				view, err := store.CacheMultiStoreWithVersion(h)
				require.NoError(t, err)
				require.Equal(t, []byte{byte(h)}, view.GetKVStore(bank).Get([]byte("key")))
			}
			_, err = store.CacheMultiStoreWithVersion(50)
			require.ErrorIs(t, err, flat.ErrPruned)
			var logs bytes.Buffer
			c := cleanup{worker: &historyWorker{}, store: store, raw: raw, source: old, last: 51, hash: hash, logger: log.NewTMJSONLoggerNoTS(&logs)}
			for range 3 {
				done, err := c.unneeded(51)
				require.NoError(t, err)
				require.False(t, done)
			}
			require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("\n")), logs.String())
			require.Contains(t, logs.String(), "history gap")
			require.Contains(t, logs.String(), `"oldest_iavl":1`)
			require.Contains(t, logs.String(), `"oldest_flat":51`)
			t.Log(logs.String())
		})
	}
}
