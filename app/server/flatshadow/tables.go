package flatshadow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/sstable"
	"github.com/cockroachdb/pebble/vfs"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
)

// A backing file may have multiple virtual tables. Defer it only when
// every range lies entirely inside the history namespace.
func historyOnly(levels [][]pebble.SSTableInfo) map[string]bool {
	files := make(map[string]bool)
	for _, level := range levels {
		for _, table := range level {
			name := table.BackingSSTNum.String() + ".sst"
			lo, hi := table.Smallest.UserKey, table.Largest.UserKey
			only := len(lo) > 0 && len(hi) > 0 && lo[0] == flat.NSHistory && hi[0] == flat.NSHistory
			prev, found := files[name]
			files[name] = only && (!found || prev)
		}
	}
	return files
}

// Check every file at handoff. On restart check all files needed to run,
// including mixed tables, before compactions can start.
func (s *Shadow) checkTables(ctx context.Context, restart bool) (err error) {
	db, err := openPebble(flatName, s.dataDir, &pebble.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if restart {
		active, err := activationState(db)
		if err != nil {
			return err
		}
		if !active {
			// A previous process verified this import. The marker alone
			// cannot prove that all of its tables survived the restart.
			raw := db.(pebbleBacked).DB()
			if height, err := flatswitch.Recorded(raw); err != nil {
				return err
			} else if height != 0 {
				atStep("checking-pending")
				if _, err := verify.Check(ctx, raw, runtime.GOMAXPROCS(0)); err != nil {
					return err
				}
			}
		}
	}
	levels, err := db.(pebbleBacked).DB().SSTables()
	if err != nil {
		return err
	}
	start := time.Now()
	var count int
	var total int64
	for name, history := range historyOnly(levels) {
		if restart && history {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := readTable(ctx, filepath.Join(s.path(flatName), name), nil)
		if err != nil {
			return fmt.Errorf("table %s of the copy: %w", name, err)
		}
		count++
		total += n
	}
	if restart {
		// A live lookup can read the first block of the next table on
		// each level. Probe past all live store names while we can repair.
		if _, err := db.Get([]byte{flat.NSLive, 0xff}); err != nil {
			return fmt.Errorf("check the first block after live records: %w", err)
		}
	}
	s.logger.Info("checked the tables of the flat copy", "tables", count, "bytes_read", total, "elapsed", time.Since(start).String())
	return nil
}

// The live database can compact a table between listing and opening it.
func (s *historyStore) checkHistoryTables(ctx context.Context) {
	levels, err := s.db.raw.SSTables()
	if err != nil {
		s.logger.Error("cannot list flat history tables", "err", err)
		return
	}
	limit := rate.NewLimiter(4<<20, 128<<10)
	for name, history := range historyOnly(levels) {
		if !history {
			continue
		}
		path := filepath.Join(s.db.worker.dir, flatName+".db", name)
		_, err := readTable(ctx, path, limit)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logger.Error("flat history table check failed", "table", name, "err", err)
		}
	}
}

type tableFile struct {
	vfs.File
	ctx   context.Context
	limit *rate.Limiter
	read  int64
}

func (f *tableFile) ReadAt(p []byte, off int64) (int, error) {
	if f.limit != nil {
		for left := len(p); left > 0; {
			n := min(left, f.limit.Burst())
			if err := f.limit.WaitN(f.ctx, n); err != nil {
				return 0, err
			}
			left -= n
		}
	}
	n, err := f.File.ReadAt(p, off)
	f.read += int64(n)
	return n, err
}

func readTable(ctx context.Context, path string, limit *rate.Limiter) (int64, error) {
	raw, err := vfs.Default.Open(path)
	if err != nil {
		return 0, err
	}
	file := &tableFile{File: raw, ctx: ctx, limit: limit}
	readable, err := sstable.NewSimpleReadable(file)
	if err != nil {
		return file.read, errors.Join(err, file.Close())
	}
	reader, err := sstable.NewReader(readable, sstable.ReaderOptions{})
	if err != nil {
		return file.read, err // NewReader has closed the file
	}
	err = reader.ValidateBlockChecksums()
	return file.read, errors.Join(err, reader.Close())
}
