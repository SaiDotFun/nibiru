package delta

import (
	"bytes"

	"github.com/tidwall/btree"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Iterator walks the committed records of store merged with the block's writes.
// Writes made after the call do not affect it.
func (b *Block) Iterator(store string, start, end []byte, reverse bool) (flat.Iterator, error) {
	b.mu.Lock() // Copy marks the tree as shared, so it needs the write lock.
	tree := b.stores[store]
	if tree != nil {
		tree = tree.Copy()
	}
	b.mu.Unlock()

	committed, err := b.committed.Iterator(store, start, end, reverse)
	if err != nil || tree == nil {
		return committed, err
	}
	it := &iterator{
		committed: committed,
		writes:    tree.Iter(),
		start:     start,
		end:       end,
		reverse:   reverse,
	}
	it.seekWrites()
	it.settle()
	return it, nil
}

type iterator struct {
	committed  flat.Iterator
	writes     btree.IterG[*write]
	start, end []byte
	reverse    bool

	write   *write // next write in range, nil when exhausted
	onWrite bool   // the current record is write, not committed
}

func (it *iterator) seekWrites() {
	var ok bool
	switch {
	case !it.reverse && it.start != nil:
		ok = it.writes.Seek(&write{key: it.start})
	case !it.reverse:
		ok = it.writes.First()
	case it.end != nil && it.writes.Seek(&write{key: it.end}):
		ok = it.writes.Prev() // end is exclusive
	default:
		ok = it.writes.Last()
	}
	it.loadWrite(ok)
}

func (it *iterator) loadWrite(ok bool) {
	it.write = nil
	if !ok {
		return
	}
	w := it.writes.Item()
	if it.start != nil && bytes.Compare(w.key, it.start) < 0 ||
		it.end != nil && bytes.Compare(w.key, it.end) >= 0 {
		return
	}
	it.write = w
}

func (it *iterator) nextWrite() {
	if it.reverse {
		it.loadWrite(it.writes.Prev())
	} else {
		it.loadWrite(it.writes.Next())
	}
}

// settle picks the next record: it drops committed records that a write
// replaces and skips deleted keys.
func (it *iterator) settle() {
	for ; it.write != nil; it.nextWrite() {
		if it.committed.Valid() {
			order := bytes.Compare(it.committed.Key(), it.write.key)
			if it.reverse {
				order = -order
			}
			if order < 0 {
				break
			}
			if order == 0 {
				it.committed.Next()
			}
		}
		if it.write.value.Present {
			it.onWrite = true
			return
		}
	}
	it.onWrite = false
}

func (it *iterator) Valid() bool {
	return it.committed.Error() == nil && (it.onWrite || it.committed.Valid())
}

func (it *iterator) Next() {
	if it.onWrite {
		it.nextWrite()
	} else {
		it.committed.Next()
	}
	it.settle()
}

func (it *iterator) Key() []byte {
	if it.onWrite {
		return it.write.key
	}
	return it.committed.Key()
}

func (it *iterator) Value() []byte {
	if it.onWrite {
		return it.write.value.Bytes
	}
	return it.committed.Value()
}

func (it *iterator) Error() error { return it.committed.Error() }

func (it *iterator) Close() error {
	it.writes.Release()
	return it.committed.Close()
}
