package iavl

import (
	"fmt"

	"github.com/cosmos/iavl"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var (
	_ Tree = (*immutableTree)(nil)
	_ Tree = (*iavl.MutableTree)(nil)
)

type (
	// Tree defines an interface that both mutable and immutable IAVL trees
	// must implement. For mutable IAVL trees, the interface is directly
	// implemented by an iavl.MutableTree. For an immutable IAVL tree, a wrapper
	// must be made.
	Tree interface {
		Has(key []byte) (bool, error)
		Get(key []byte) ([]byte, error)
		Set(key, value []byte) (bool, error)
		Remove(key []byte) ([]byte, bool, error)
		SaveVersion() ([]byte, int64, error)
		DeleteVersion(version int64) error
		DeleteVersions(versions ...int64) error
		Version() int64
		Hash() ([]byte, error)
		WorkingHash() ([]byte, error)
		VersionExists(version int64) bool
		GetVersioned(key []byte, version int64) ([]byte, error)
		GetImmutable(version int64) (*iavl.ImmutableTree, error)
		SetInitialVersion(version uint64)
		Iterator(start, end []byte, ascending bool) (types.Iterator, error)
		AvailableVersions() []int
		LoadVersionForOverwriting(targetVersion int64) (int64, error)
		LazyLoadVersionForOverwriting(targetVersion int64) (int64, error)
	}

	// immutableTree is a simple wrapper around a reference to an iavl.ImmutableTree
	// that implements the Tree interface. It should only be used for querying
	// and iteration, specifically at previous heights.
	immutableTree struct {
		*iavl.ImmutableTree
		parent *Store
	}
)

func (it *immutableTree) Set(_, _ []byte) (bool, error) {
	panic("cannot call 'Set' on an immutable IAVL tree")
}

func (it *immutableTree) Remove(_ []byte) ([]byte, bool, error) {
	panic("cannot call 'Remove' on an immutable IAVL tree")
}

func (it *immutableTree) WorkingHash() ([]byte, error) {
	panic("cannot call 'WorkingHash' on an immutable IAVL tree")
}

func (it *immutableTree) SaveVersion() ([]byte, int64, error) {
	panic("cannot call 'SaveVersion' on an immutable IAVL tree")
}

func (it *immutableTree) DeleteVersion(_ int64) error {
	panic("cannot call 'DeleteVersion' on an immutable IAVL tree")
}

func (it *immutableTree) DeleteVersions(_ ...int64) error {
	panic("cannot call 'DeleteVersions' on an immutable IAVL tree")
}

func (it *immutableTree) SetInitialVersion(_ uint64) {
	panic("cannot call 'SetInitialVersion' on an immutable IAVL tree")
}

func (it *immutableTree) VersionExists(version int64) bool {
	return it.Version() == version
}

func (it *immutableTree) GetVersioned(key []byte, version int64) ([]byte, error) {
	if it.Version() != version {
		return nil, fmt.Errorf("version mismatch on immutable IAVL tree; got: %d, expected: %d", version, it.Version())
	}

	return it.Get(key)
}

func (it *immutableTree) GetImmutable(version int64) (*iavl.ImmutableTree, error) {
	if it.Version() != version {
		return nil, fmt.Errorf("version mismatch on immutable IAVL tree; got: %d, expected: %d", version, it.Version())
	}

	return it.ImmutableTree, nil
}

func (it *immutableTree) AvailableVersions() []int {
	return []int{}
}

func (it *immutableTree) LoadVersionForOverwriting(targetVersion int64) (int64, error) {
	panic("cannot call 'LoadVersionForOverwriting' on an immutable IAVL tree")
}

func (it *immutableTree) LazyLoadVersionForOverwriting(targetVersion int64) (int64, error) {
	panic("cannot call 'LazyLoadVersionForOverwriting' on an immutable IAVL tree")
}

// IAVL v0.20.0 uses the mutable node database's fast index even for immutable
// reads. SaveVersion changes its storageVersion and latestVersion. Protect
// fast lookups and the choice of iterator, without locking a whole query.
func (it *immutableTree) Get(key []byte) ([]byte, error) {
	it.parent.versionMu.RLock()
	defer it.parent.versionMu.RUnlock()
	return it.ImmutableTree.Get(key)
}

func (it *immutableTree) iterator(start, end []byte, ascending bool) (types.Iterator, error) {
	// MemDB scans hold a read lock while the iterator is paused. Commit
	// needs that lock for writes before a nested Get can proceed.
	if !it.parent.fastIterators {
		return iavl.NewIterator(start, end, ascending, it.ImmutableTree), nil
	}
	it.parent.versionMu.RLock()
	defer it.parent.versionMu.RUnlock()
	return it.ImmutableTree.Iterator(start, end, ascending)
}

// Iterator checks the length of completed historical scans. IAVL v0.20.0's
// tree iterator reports a missing child as exhaustion, even on its first step.
// The fast index uses a different iterator and does not walk child nodes.
func (it *immutableTree) Iterator(start, end []byte, ascending bool) (types.Iterator, error) {
	iter, err := it.iterator(start, end, ascending)
	if err != nil {
		return nil, err
	}
	walk, ok := iter.(*iavl.Iterator)
	if !ok {
		return iter, nil
	}
	checked := &rangeIterator{Iterator: walk, tree: it.ImmutableTree}
	checked.checkEnd()
	return checked, nil
}

type rangeIterator struct {
	*iavl.Iterator
	tree *iavl.ImmutableTree
	read int64
}

func (iter *rangeIterator) Next() {
	iter.Iterator.Next()
	iter.read++
	iter.checkEnd()
}

// Check only at exhaustion so closing a page early needs no extra reads.
// GetWithIndex returns the insertion position even for an absent bound.
func (iter *rangeIterator) checkEnd() {
	if iter.Valid() {
		return
	}
	start, end := iter.Domain()
	first, limit := int64(0), iter.tree.Size()
	if start != nil {
		first = iter.index(start)
	}
	if end != nil {
		limit = iter.index(end)
	}
	if want := max(limit-first, 0); iter.read != want {
		panic(fmt.Errorf("IAVL version %d: read %d of %d keys", iter.tree.Version(), iter.read, want))
	}
}

func (iter *rangeIterator) index(key []byte) int64 {
	index, _, err := iter.tree.GetWithIndex(key)
	if err != nil {
		panic(err)
	}
	return index
}
