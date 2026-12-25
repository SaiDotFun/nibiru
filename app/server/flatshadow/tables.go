package flatshadow

import (
	"context"
	"errors"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/sstable"
	"github.com/cockroachdb/pebble/vfs"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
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
