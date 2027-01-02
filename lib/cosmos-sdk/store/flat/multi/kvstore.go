package multi

import (
	"io"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/tracekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var (
	_ types.KVStore       = (*view)(nil)
	_ types.CommitKVStore = (*workingStore)(nil)
)

// view is one store of a flat.Reader as a read-only KVStore. Read errors
// panic, as they do in the other stores: a wrong answer would be worse.
type view struct {
	name   string
	reader func() flat.Reader
	fail   func(error) // panics; nil means panic(err)
}

func (v *view) failRead(err error) {
	if v.fail != nil {
		v.fail(err)
	}
	panic(err)
}

func (v *view) GetStoreType() types.StoreType { return types.StoreTypeIAVL }

func (v *view) Get(key []byte) []byte {
	types.AssertValidKey(key)
	value, err := v.reader().Get(v.name, key)
	if err != nil {
		v.failRead(err)
	}
	if !value.Present {
		return nil
	}
	if value.Bytes == nil {
		return []byte{} // nil would mean absent
	}
	return value.Bytes
}

func (v *view) Has(key []byte) bool { return v.Get(key) != nil }

func (v *view) Set(_, _ []byte) { panic("cannot write to store " + v.name + " at a past height") }

func (v *view) Delete(_ []byte) { panic("cannot delete from store " + v.name + " at a past height") }

func (v *view) Iterator(start, end []byte) types.Iterator {
	return v.iterator(start, end, false)
}

func (v *view) ReverseIterator(start, end []byte) types.Iterator {
	return v.iterator(start, end, true)
}

func (v *view) iterator(start, end []byte, reverse bool) types.Iterator {
	r := v.reader()
	it, err := r.Iterator(v.name, start, end, reverse)
	if err != nil {
		v.failRead(err)
	}
	return &iterator{Iterator: it, start: start, end: end, fail: v.failRead}
}

func (v *view) CacheWrap() types.CacheWrap { return cachekv.NewStore(v) }

func (v *view) CacheWrapWithTrace(w io.Writer, tc types.TraceContext) types.CacheWrap {
	return cachekv.NewStore(tracekv.NewStore(v, w, tc))
}

// iterator copies keys and values, which SDK callers keep across Next, and
// panics on a read error, which they do not check.
type iterator struct {
	flat.Iterator
	start, end []byte
	fail       func(error)
}

func (it *iterator) Domain() (start, end []byte) { return it.start, it.end }

func (it *iterator) Valid() bool {
	if it.Iterator.Valid() {
		return true
	}
	if err := it.Error(); err != nil {
		it.fail(err)
	}
	return false
}

func (it *iterator) Next() {
	it.assertValid()
	it.Iterator.Next()
}

func (it *iterator) Key() []byte {
	it.assertValid()
	return append([]byte{}, it.Iterator.Key()...)
}

func (it *iterator) Value() []byte {
	it.assertValid()
	return append([]byte{}, it.Iterator.Value()...)
}

func (it *iterator) assertValid() {
	if !it.Valid() {
		panic("iterator is invalid")
	}
}

// workingStore is a mounted persistent store: the last committed state with
// the writes of the block being built. Only the multistore commits it.
type workingStore struct {
	view
	multi *Store
}

func newWorkingStore(multi *Store, name string) *workingStore {
	return &workingStore{
		view:  view{name: name, reader: func() flat.Reader { return multi.block.Load() }, fail: multi.failRead},
		multi: multi,
	}
}

func (s *workingStore) Set(key, value []byte) {
	types.AssertValidKey(key)
	types.AssertValidValue(value)
	s.multi.block.Load().Set(s.name, key, value)
}

func (s *workingStore) Delete(key []byte) {
	types.AssertValidKey(key)
	s.multi.block.Load().Delete(s.name, key)
}

func (s *workingStore) CacheWrap() types.CacheWrap { return cachekv.NewStore(s) }

func (s *workingStore) CacheWrapWithTrace(w io.Writer, tc types.TraceContext) types.CacheWrap {
	return cachekv.NewStore(tracekv.NewStore(s, w, tc))
}

func (s *workingStore) Commit() types.CommitID {
	panic("store " + s.name + " is committed by its multistore")
}

// LastCommitID implements types.Committer.
func (s *workingStore) LastCommitID() types.CommitID { return s.multi.storeCommitID(s.name) }

// WorkingHash implements types.Committer.
func (s *workingStore) WorkingHash() []byte {
	return s.multi.prepare().storeHash(s.name)
}

// SetPruning does nothing: pruning is set on the multistore.
func (s *workingStore) SetPruning(pruningtypes.PruningOptions) {}

// GetPruning implements types.Committer.
func (s *workingStore) GetPruning() pruningtypes.PruningOptions {
	return pruningtypes.NewPruningOptions(pruningtypes.PruningUndefined)
}
