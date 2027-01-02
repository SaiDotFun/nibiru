// Package delta collects one block's writes on top of a committed view and
// reduces them to the block's net change, a flat.Delta.
package delta

import (
	"bytes"
	"fmt"
	"slices"
	"sync"

	"github.com/tidwall/btree"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

var _ flat.Reader = (*Block)(nil)

// write is the latest state written to one key during the block. Overwriting a
// key replaces its write and carries the committed value over, so iterators on
// an older copy of the tree keep seeing the state they started from.
type write struct {
	key   []byte
	value flat.Value

	// old is the committed value, loaded by the first Prepare that sees the key.
	old    flat.Value
	hasOld bool
}

func newTree() *btree.BTreeG[*write] {
	return btree.NewBTreeGOptions(func(a, b *write) bool {
		return bytes.Compare(a.key, b.key) < 0
	}, btree.Options{Degree: 32, NoLocks: true})
}

// Block holds the uncommitted writes of one block. As a flat.Reader it serves
// the committed view with those writes applied. It is safe for concurrent use.
//
// Reverted transaction branches must be discarded before they reach the Block,
// which the SDK's cache stores already do.
type Block struct {
	committed flat.Reader

	mu     sync.RWMutex
	stores map[string]*btree.BTreeG[*write]
	// prepared is valid until the next write.
	prepared   []flat.StoreDelta
	isPrepared bool
}

// NewBlock starts a block on top of committed. The Block does not take
// ownership: the caller closes committed after it is done with the Block.
func NewBlock(committed flat.Reader) *Block {
	return &Block{committed: committed, stores: map[string]*btree.BTreeG[*write]{}}
}

// Height is the committed height the block builds on.
func (b *Block) Height() int64 { return b.committed.Height() }

// Close does nothing. See NewBlock.
func (b *Block) Close() error { return nil }

// Set writes a present value. A nil value is stored as present and empty. The
// Block keeps both slices, so the caller must not modify them afterwards.
func (b *Block) Set(store string, key, value []byte) {
	b.put(store, &write{key: key, value: flat.Value{Present: true, Bytes: value}})
}

// Delete makes key absent. The Block keeps the key slice.
func (b *Block) Delete(store string, key []byte) {
	b.put(store, &write{key: key})
}

func (b *Block) put(store string, w *write) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tree := b.stores[store]
	if tree == nil {
		tree = newTree()
		b.stores[store] = tree
	}
	if prev, replaced := tree.Set(w); replaced {
		w.old, w.hasOld = prev.old, prev.hasOld
	}
	b.prepared, b.isPrepared = nil, false
}

// Get returns the block's latest state of key.
func (b *Block) Get(store string, key []byte) (flat.Value, error) {
	b.mu.RLock()
	if tree := b.stores[store]; tree != nil {
		if w, ok := tree.Get(&write{key: key}); ok {
			b.mu.RUnlock()
			return w.value, nil
		}
	}
	b.mu.RUnlock()
	return b.committed.Get(store, key)
}

// Prepare returns the block's net change stamped with height. Changes hold the
// committed value and the final value of each key that differs, in key order.
// Stores without a net change are left out.
//
// Calling Prepare again without a write in between returns the same changes
// without any reads. After more writes, only keys that no earlier Prepare saw
// are read from the committed view. The result is shared: do not modify it.
func (b *Block) Prepare(height int64) (flat.Delta, error) {
	if height <= b.committed.Height() {
		return flat.Delta{}, fmt.Errorf(
			"delta: block height %d is not above committed height %d",
			height, b.committed.Height(),
		)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isPrepared {
		stores, err := b.netChanges()
		if err != nil {
			return flat.Delta{}, err
		}
		b.prepared, b.isPrepared = stores, true
	}
	return flat.Delta{Height: height, Stores: b.prepared}, nil
}

func (b *Block) netChanges() ([]flat.StoreDelta, error) {
	names := make([]string, 0, len(b.stores))
	for name := range b.stores {
		names = append(names, name)
	}
	slices.Sort(names)

	var out []flat.StoreDelta
	for _, name := range names {
		var (
			changes []flat.Change
			err     error
		)
		b.stores[name].Scan(func(w *write) bool {
			if !w.hasOld {
				if w.old, err = b.committed.Get(name, w.key); err != nil {
					err = fmt.Errorf("delta: committed value of %s/%x: %w", name, w.key, err)
					return false
				}
				w.hasOld = true
			}
			if w.old.Present != w.value.Present || !bytes.Equal(w.old.Bytes, w.value.Bytes) {
				changes = append(changes, flat.Change{Key: w.key, Old: w.old, New: w.value})
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		if len(changes) > 0 {
			out = append(out, flat.StoreDelta{Store: name, Changes: changes})
		}
	}
	return out, nil
}
