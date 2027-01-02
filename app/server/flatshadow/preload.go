package flatshadow

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

var activeLogger func(log.Logger, string) pebble.Logger

// OpenImportDB gives each temporary handle at most one sixteenth of the
// available budget. Both handles close before the application opens.
func OpenImportDB(name, dir string, logger log.Logger) (dbm.DB, error) {
	size := importCacheSize(availableForTables(os.ReadFile))
	if openPebble == nil {
		return cmtcfg.OpenDBWithLogger(name, dbm.PebbleDBBackend, dir, logger)
	}
	// Source compaction can retire the tables we are about to read.
	// The destination still needs compaction to keep up with writes.
	opts := &pebble.Options{DisableAutomaticCompactions: name == "application"}
	if size > 0 {
		opts.Cache = pebble.NewCache(size)
		defer opts.Cache.Unref()
	}
	if logger != nil {
		opts.Logger = activeLogger(logger, name)
	}
	return openPebble(name, dir, opts)
}

func importCacheSize(budget uint64) int64 {
	size := min(budget/16, 256<<20)
	if size <= 8<<20 {
		return 0
	}
	return int64(size)
}

type preloadHint struct {
	store    string
	finished <-chan struct{}
}

// Only the direct import reads ahead. The worker owns no database handles,
// so a slow disk cannot hold up a close, a repair or the first vote.
func (s *Shadow) preload(appDB dbm.DB, direct bool) func(context.Context, string, <-chan struct{}) {
	source, ok := appDB.(pebbleBacked)
	if !direct {
		s.logger.Info("skipping flat preload", "reason", "repair")
		return nil
	}
	if !ok {
		reason := "no direct Pebble source"
		switch appDB.(type) {
		case *dbm.GoLevelDB:
			reason = "LevelDB uses the same checks without read-ahead and may take longer"
		case retainedSource:
			reason = "retained height"
		}
		s.logger.Info("skipping flat preload", "reason", reason)
		return nil
	}
	levels, err := source.DB().SSTables()
	if err != nil {
		s.logger.Info("skipping flat preload", "reason", err)
		return nil
	}
	dir := s.path("application")
	var pending chan preloadHint
	return func(ctx context.Context, store string, finished <-chan struct{}) {
		if pending == nil {
			pending = make(chan preloadHint, 1)
			s.logger.Info("starting flat preload")
			go preloadStores(ctx, dir, levels, pending, s.logger, discardTable, func() uint64 { return availableForTables(os.ReadFile) })
		}
		// Keep only the newest hint if the disk is behind.
		select {
		case <-pending:
		default:
		}
		pending <- preloadHint{store, finished}
	}
}

func nodeFiles(levels [][]pebble.SSTableInfo, store string, previous map[string]bool) ([]string, uint64) {
	lo, hi := []byte("s/k:"+store+"/n"), []byte("s/k:"+store+"/o")
	var files []string
	var size uint64
	for _, level := range levels {
		for _, t := range level {
			if bytes.Compare(t.Largest.UserKey, lo) < 0 || bytes.Compare(t.Smallest.UserKey, hi) >= 0 {
				continue
			}
			name := t.BackingSSTNum.String() + ".sst"
			// Keep shared tables even if the next store is too large to preload.
			delete(previous, name)
			// A virtual table's size need not cover its whole backing file.
			if t.Virtual || t.Size > ^uint64(0)-size {
				size = ^uint64(0)
			} else {
				size += t.Size
			}
			files = append(files, name)
		}
	}
	return files, size
}

func preloadStores(ctx context.Context, dir string, levels [][]pebble.SSTableInfo, pending <-chan preloadHint, logger log.Logger, discard func(string), available func() uint64) {
	previous := make(map[string]bool)
	buf := make([]byte, 256<<10)
	for {
		select {
		case <-ctx.Done():
			return
		case hint, ok := <-pending:
			if !ok {
				return
			}
			store := hint.store
			files, size := nodeFiles(levels, store, previous)
			for name := range previous {
				if ctx.Err() != nil {
					return
				}
				discard(filepath.Join(dir, name))
			}
			// Ordinary point reads also populate the cache when a store
			// cannot fit. Remember its files until its readers finish.
			clear(previous)
			for _, name := range files {
				previous[name] = true
			}
			budget := available()
			if len(files) == 0 || size > budget {
				logger.Info("skipping store preload", "store", store, "budget", budget, "reason", "no fitting node range")
			} else if err := readAhead(ctx, dir, files, buf, pending); err != nil {
				logger.Info("stopped store preload", "store", store, "reason", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-hint.finished:
			}
		}
	}
}

func readAhead(ctx context.Context, dir string, files []string, buf []byte, pending <-chan preloadHint) error {
	for _, name := range files {
		if ctx.Err() != nil || len(pending) > 0 {
			break
		}
		f, err := os.Open(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		adviseSequential(f)
		for ctx.Err() == nil && len(pending) == 0 {
			if _, err = f.Read(buf); err != nil {
				break
			}
		}
		f.Close()
		if err != nil && err != io.EOF {
			return err
		}
	}
	return nil
}

// Leave a GiB for the node, output and OS. On Linux use the tighter of
// MemAvailable and every enclosing cgroup v2 limit. Unknown means no hints.
func availableForTables(read func(string) ([]byte, error)) uint64 {
	mem, err := read("/proc/meminfo")
	if err != nil {
		return 0
	}
	available := memoryField(mem, "MemAvailable:") * 1024
	group, err := read("/proc/self/cgroup")
	if err != nil || !bytes.HasPrefix(group, []byte("0::/")) {
		return 0
	}
	const root = "/sys/fs/cgroup"
	for dir := filepath.Join(root, filepath.Clean(strings.TrimSpace(string(group[3:])))); dir != filepath.Dir(root); dir = filepath.Dir(dir) {
		raw, err := read(dir + "/memory.max")
		if dir == root && os.IsNotExist(err) {
			break
		}
		if err != nil {
			return 0
		}
		if strings.TrimSpace(string(raw)) == "max" {
			continue
		}
		limit, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			return 0
		}
		current, err := read(dir + "/memory.current")
		if err != nil {
			return 0
		}
		used, err := strconv.ParseUint(strings.TrimSpace(string(current)), 10, 64)
		if err != nil {
			return 0
		}
		// Inactive file pages can be reclaimed for the next store.
		stat, _ := read(dir + "/memory.stat")
		used -= min(used, memoryField(stat, "inactive_file"))
		available = min(available, limit-min(limit, used))
	}
	const reserve = 1 << 30
	return available - min(available, reserve)
}

func memoryField(data []byte, key string) uint64 {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == key {
			n, _ := strconv.ParseUint(fields[1], 10, 64)
			return n
		}
	}
	return 0
}
