//go:build cgo

package archive

import (
	"bytes"
	"fmt"
	"strconv"
	"sync"

	dbm "github.com/cometbft/cometbft-db"
)

type reader struct {
	dbm.DB
	first, last int64
	load        func(start int64) ([]byte, error)

	mu      sync.Mutex
	start   int64
	records map[string][]byte
}

// NewReader returns a DB for store.OpenBlockStore on a closed copy. Get serves
// metadata and parts in [first, last] from verified frames. All other operations
// use the original DB. Keep the source intact and immutable while reading.
// load takes the first height of each frame, starting at first in steps of
// FrameHeights. Only the final frame may be shorter.
func NewReader(db dbm.DB, first, last int64, load func(start int64) ([]byte, error)) (dbm.DB, error) {
	if db == nil || first < 1 || last < first || load == nil {
		return nil, fmt.Errorf("invalid archive reader for heights %d..%d", first, last)
	}
	return &reader{DB: db, first: first, last: last, load: load}, nil
}

func (r *reader) Get(key []byte) ([]byte, error) {
	if len(key) < 3 || key[1] != ':' || (key[0] != 'H' && key[0] != 'P') {
		return r.DB.Get(key)
	}
	number, _, _ := bytes.Cut(key[2:], []byte(":"))
	height, err := strconv.ParseInt(string(number), 10, 64)
	if err != nil || height < r.first || height > r.last {
		return r.DB.Get(key)
	}
	start := height - (height-r.first)%FrameHeights

	// Bound the cache to one frame and allow one decode at a time. Recent
	// reads bypass the lock even when an archive read is waiting on disk.
	r.mu.Lock()
	defer r.mu.Unlock()
	if start != r.start {
		data, err := r.load(start)
		if err != nil {
			return nil, fmt.Errorf("load frame at %d: %w", start, err)
		}
		last := start + min(r.last-start, FrameHeights-1)
		records, err := decodeFrame(start, last, data)
		if err != nil {
			return nil, fmt.Errorf("decode frame at %d: %w", start, err)
		}
		r.start, r.records = start, records
	}
	return bytes.Clone(r.records[string(key)]), nil
}
