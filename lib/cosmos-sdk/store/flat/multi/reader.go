package multi

import (
	"errors"
	"runtime"
	"sync"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
)

var _ flat.Reader = (*pinned)(nil)

var errClosed = errors.New("the flat store is closed")

// readers tracks the open database snapshots of one Store. Pebble reports an
// error if any is still open when the database closes.
type readers struct {
	mu     sync.Mutex
	open   map[*handle]struct{}
	closed bool
	scans  sync.WaitGroup // calls that hold an iterator until they return
}

// startScan makes closeAll wait until the caller calls r.scans.Done.
func (r *readers) startScan() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errClosed
	}
	r.scans.Add(1)
	return nil
}

func (r *readers) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// handle is a history reader that can be closed while others read from it.
type handle struct {
	mu     sync.RWMutex
	reader *history.Reader // nil once closed
}

func (h *handle) close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reader == nil {
		return nil
	}
	reader := h.reader
	h.reader = nil
	return reader.Close()
}

// pin opens a reader at height. Every SDK context holds a CacheMultiStore,
// which has no Close, so the garbage collector closes the reader after its last
// use, or closeAll does if the Store closes first.
func (r *readers) pin(db *pebble.DB, height int64) (*pinned, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errClosed
	}
	reader, err := history.NewReader(db, height)
	if err != nil {
		return nil, err
	}
	h := &handle{reader: reader}
	if r.open == nil {
		r.open = map[*handle]struct{}{}
	}
	r.open[h] = struct{}{}
	p := &pinned{handle: h, height: height}
	runtime.AddCleanup(p, r.release, h)
	return p, nil
}

// release closes a reader now. Use it where the last read is known, so that
// snapshots do not pile up until the next collection.
func (r *readers) release(h *handle) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.open, h)
	_ = h.close()
}

func (r *readers) closeAll() (err error) {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.scans.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	for h := range r.open {
		err = errors.Join(err, h.close())
	}
	r.open = nil
	return err
}

// pinned reads one height from one database snapshot. See readers.pin.
type pinned struct {
	handle *handle
	height int64
}

func (p *pinned) Height() int64 { return p.height }

// Close does nothing. See readers.pin.
func (p *pinned) Close() error { return nil }

func (p *pinned) Get(store string, key []byte) (flat.Value, error) {
	defer runtime.KeepAlive(p) // or the collector may close the reader first
	p.handle.mu.RLock()
	defer p.handle.mu.RUnlock()
	if p.handle.reader == nil {
		return flat.Value{}, errClosed
	}
	return p.handle.reader.Get(store, key)
}

// Iterator returns an iterator that outlives the reader: Pebble iterators hold
// their own reference to the files they read. The caller must close it before
// the database closes.
func (p *pinned) Iterator(store string, start, end []byte, reverse bool) (flat.Iterator, error) {
	defer runtime.KeepAlive(p)
	p.handle.mu.RLock()
	defer p.handle.mu.RUnlock()
	if p.handle.reader == nil {
		return nil, errClosed
	}
	return p.handle.reader.Iterator(store, start, end, reverse)
}

// emptyReader is the state before the first commit of a new chain.
type emptyReader struct{}

func (emptyReader) Height() int64                          { return 0 }
func (emptyReader) Close() error                           { return nil }
func (emptyReader) Get(string, []byte) (flat.Value, error) { return flat.Value{}, nil }
func (emptyReader) Iterator(string, []byte, []byte, bool) (flat.Iterator, error) {
	return emptyIterator{}, nil
}

type emptyIterator struct{}

func (emptyIterator) Valid() bool   { return false }
func (emptyIterator) Next()         { panic("iterator is invalid") }
func (emptyIterator) Key() []byte   { panic("iterator is invalid") }
func (emptyIterator) Value() []byte { panic("iterator is invalid") }
func (emptyIterator) Error() error  { return nil }
func (emptyIterator) Close() error  { return nil }
