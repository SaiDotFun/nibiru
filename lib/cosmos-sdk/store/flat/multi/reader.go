package multi

import (
	"runtime"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
)

var _ flat.Reader = (*pinned)(nil)

// pinned is a history reader that releases its database snapshot when it is
// garbage collected. Every SDK context holds a CacheMultiStore, which has no
// Close, so nothing else can tell when the last read is done.
type pinned struct{ inner *history.Reader }

func newPinned(db *pebble.DB, height int64) (*pinned, error) {
	inner, err := history.NewReader(db, height)
	if err != nil {
		return nil, err
	}
	p := &pinned{inner: inner}
	runtime.AddCleanup(p, func(r *history.Reader) { _ = r.Close() }, inner)
	return p, nil
}

func (p *pinned) Height() int64 { return p.inner.Height() }

// Close does nothing. See pinned.
func (p *pinned) Close() error { return nil }

func (p *pinned) Get(store string, key []byte) (flat.Value, error) {
	defer runtime.KeepAlive(p)
	return p.inner.Get(store, key)
}

// Iterator returns an iterator that stays valid after p is collected: Pebble
// iterators hold their own reference to the files they read.
func (p *pinned) Iterator(store string, start, end []byte, reverse bool) (flat.Iterator, error) {
	defer runtime.KeepAlive(p)
	return p.inner.Iterator(store, start, end, reverse)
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
