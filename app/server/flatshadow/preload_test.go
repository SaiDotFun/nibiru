//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

func TestPreloadBudget(t *testing.T) {
	const root = "/sys/fs/cgroup"
	data := map[string]string{
		"/proc/meminfo":                   "MemAvailable: 12582912 kB\n",
		"/proc/self/cgroup":               "0::/parent/child\n",
		root + "/parent/child/memory.max": "max\n",
		root + "/parent/memory.max":       "6442450944\n",
		root + "/parent/memory.current":   "3221225472\n",
		root + "/parent/memory.stat":      "inactive_file 2147483648\n",
	}
	read := func(path string) ([]byte, error) {
		if value, ok := data[path]; ok {
			return []byte(value), nil
		}
		return nil, os.ErrNotExist
	}
	require.Equal(t, uint64(4<<30), availableForTables(read))
	data["/proc/meminfo"] = "MemAvailable: 2097152 kB"
	require.Equal(t, uint64(1<<30), availableForTables(read))
	data[root+"/parent/memory.current"] = "unavailable"
	require.Zero(t, availableForTables(read))
}

func TestPreloadRange(t *testing.T) {
	table := func(num int, lo, hi string) pebble.SSTableInfo {
		var row pebble.SSTableInfo
		row.BackingSSTNum = pebble.FileNum(num)
		row.Smallest.UserKey = []byte("s/k:bank/" + lo)
		row.Largest.UserKey = []byte("s/k:bank/" + hi)
		row.Size = 12
		return row
	}
	levels := [][]pebble.SSTableInfo{{table(1, "f", "g"), table(2, "m", "n")}, {table(3, "na", "p"), table(4, "o", "p")}}
	files, size := nodeFiles(levels, "bank", nil)
	require.Equal(t, []string{"000002.sst", "000003.sst"}, files)
	require.Equal(t, uint64(24), size)
	levels[1][0].Virtual = true
	_, size = nodeFiles(levels, "bank", nil)
	require.Equal(t, ^uint64(0), size)
}

func TestPreloadDropsFinishedStore(t *testing.T) {
	table := func(num int, lo, hi string, size uint64) pebble.SSTableInfo {
		var row pebble.SSTableInfo
		row.BackingSSTNum = pebble.FileNum(num)
		row.Smallest.UserKey = []byte("s/k:" + lo + "/n")
		row.Largest.UserKey = []byte("s/k:" + hi + "/n")
		row.Size = size
		return row
	}
	levels := [][]pebble.SSTableInfo{{
		table(1, "acc", "acc", 1),
		table(2, "staking", "staking", 3),
		table(3, "acc", "staking", 1),
		table(4, "wasm", "wasm", 1),
	}}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		pending := make(chan preloadHint, 3)
		acc, staking, wasm := make(chan struct{}), make(chan struct{}), make(chan struct{})
		pending <- preloadHint{"acc", acc}
		pending <- preloadHint{"staking", staking}
		pending <- preloadHint{"wasm", wasm}
		close(wasm)
		close(pending)
		var dropped []string
		var counts []int
		go preloadStores(t.Context(), dir, levels, pending, log.NewNopLogger(), func(path string) {
			dropped = append(dropped, filepath.Base(path))
		}, func() uint64 {
			counts = append(counts, len(dropped))
			return 2 // Only staking exceeds the budget.
		})
		synctest.Wait()
		require.Empty(t, dropped, "acc still has readers")
		close(acc)
		synctest.Wait()
		require.Equal(t, []string{"000001.sst"}, dropped, "staking still needs the shared table")
		close(staking)
		synctest.Wait()
		require.ElementsMatch(t, []string{"000001.sst", "000002.sst", "000003.sst"}, dropped)
		require.Equal(t, []int{0, 1, 3}, counts, "measure memory after dropping finished files")
	})
}

func TestImportCacheSize(t *testing.T) {
	require.Zero(t, importCacheSize(0))
	require.Zero(t, importCacheSize(128<<20))
	require.Equal(t, int64(64<<20), importCacheSize(1<<30))
	require.Equal(t, int64(256<<20), importCacheSize(8<<30))
}

type preloadLog struct {
	log.Logger
	started bool
}

func (l *preloadLog) With(...any) log.Logger { return l }
func (l *preloadLog) Info(msg string, args ...any) {
	if msg == "starting flat preload" {
		l.started = true
	}
}

func TestPreloadImport(t *testing.T) {
	n := newNode(t)
	defer n.db.Close()
	n.blocks(2)
	source, err := openSource(n.db, log.NewNopLogger())
	require.NoError(t, err)
	run := func(direct bool) []byte {
		logger := &preloadLog{Logger: log.NewNopLogger()}
		s := newChooser(n.dir, logger)
		require.NoError(t, s.claim())
		require.NoError(t, s.rebuild(t.Context(), n.db, source, direct))
		require.Equal(t, direct, logger.started)
		db, _, err := s.openFlat()
		require.NoError(t, err)
		id, err := flatTip(db)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		return id.Hash
	}
	require.Equal(t, run(false), run(true))
}

func TestPreloadReadFailure(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "000001.sst"), 0700))
	files := []string{"000001.sst"}
	require.Error(t, readAhead(t.Context(), dir, files, make([]byte, 4096), nil))
	next := make(chan preloadHint, 1)
	next <- preloadHint{store: "newer"}
	require.NoError(t, readAhead(t.Context(), dir, files, make([]byte, 4096), next))
}

func TestPreloadRetiredFile(t *testing.T) {
	dir := t.TempDir()
	files := []string{"000001.sst", "000002.sst"}
	for _, name := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0600))
	}
	require.NoError(t, os.Remove(filepath.Join(dir, files[0])))
	buf := make([]byte, 64)
	require.NoError(t, readAhead(t.Context(), dir, files, buf, nil))
	require.Equal(t, files[1], string(buf[:len(files[1])]))
}

func TestPreloadCompaction(t *testing.T) {
	original := openPebble
	defer func() { openPebble = original }()
	seen := map[string]bool{}
	openPebble = func(name, dir string, opts *pebble.Options) (dbm.DB, error) {
		seen[name] = opts.DisableAutomaticCompactions
		return original(name, dir, opts)
	}
	for _, name := range []string{"application", flatName} {
		db, err := OpenImportDB(name, t.TempDir(), log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}
	require.Equal(t, map[string]bool{"application": true, flatName: false}, seen)
}

func TestPreloadOnlyForDirectPebbleImport(t *testing.T) {
	s := &Shadow{dataDir: t.TempDir(), logger: log.NewNopLogger()}
	db, err := OpenImportDB("application", s.dataDir, s.logger)
	require.NoError(t, err)
	defer db.Close()
	require.NotNil(t, s.preload(db, true))
	require.Nil(t, s.preload(db, false))
	require.Nil(t, s.preload(retainedSource{DB: db}, true))
}
