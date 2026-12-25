//go:build linux && pebbledb && flatprofile

package live

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// These are candidate read paths for the import's walk. Each supplies raw node
// bytes. tree.node still checks every node it uses against its hash.

const hashSize = 32

// nodeHash returns the store prefix and hash if key names an IAVL node.
func nodeHash(key []byte) (prefix string, hash []byte, ok bool) {
	n := len(key) - hashSize - 1
	if n < 5 || key[n] != 'n' || key[n-1] != '/' || string(key[:4]) != "s/k:" {
		return "", nil, false
	}
	return string(key[:n]), key[n+1:], true
}

// branchTable serves branches from memory after reading each store's nodes once
// in key order. Leaves and stores that it skipped are read from the source.
type branchTable struct {
	Source
	stores map[string]*branches
	misses atomic.Int64
}

// branches holds raw nodes in ascending hash order.
type branches struct {
	hashes [][hashSize]byte
	ends   []uint64
	raw    []byte
}

func (b *branches) find(hash []byte) (int, bool) {
	return slices.BinarySearchFunc(b.hashes, hash, func(h [hashSize]byte, want []byte) int {
		return bytes.Compare(h[:], want)
	})
}

func (b *branches) at(i int) []byte {
	start := uint64(0)
	if i > 0 {
		start = b.ends[i-1]
	}
	return b.raw[start:b.ends[i]:b.ends[i]]
}

func (b *branches) add(hash, raw []byte) {
	b.hashes = append(b.hashes, [hashSize]byte(hash))
	b.raw = append(b.raw, raw...)
	b.ends = append(b.ends, uint64(len(b.raw)))
}

func (b *branchTable) Get(key []byte) ([]byte, error) {
	if prefix, hash, ok := nodeHash(key); ok {
		if s := b.stores[prefix]; s != nil {
			if i, ok := s.find(hash); ok {
				return s.at(i), nil
			}
		}
	}
	b.misses.Add(1)
	return b.Source.Get(key)
}

// scanCounts says how many nodes one key-order scan read, and how many of them
// the committed root does not reach.
type scanCounts struct {
	Store                          string
	Branches, Leaves               int64
	DeadBranches, DeadLeaves, Live int64
	Bytes                          int64
	Skipped                        bool
}

// newBranchTable scans the node ranges of the stores that want accepts. It then
// follows the root through the branches it read and keeps only those.
func newBranchTable(
	ctx context.Context, src Source, info *storetypes.CommitInfo, want func(store string, live int64) (bool, error),
) (*branchTable, []scanCounts, error) {
	out := &branchTable{Source: src, stores: map[string]*branches{}}
	var counts []scanCounts
	for _, store := range info.StoreInfos {
		t, err := openTree(src, store.Name, info.Version, store.CommitId.Hash)
		if err != nil {
			return nil, nil, err
		}
		if t.root == nil {
			continue
		}
		root, err := t.node(t.root)
		if err != nil {
			return nil, nil, err
		}
		c := scanCounts{Store: store.Name, Live: 2*root.Size - 1}
		if ok, err := want(store.Name, c.Live); err != nil {
			return nil, nil, err
		} else if !ok {
			c.Skipped = true
			counts = append(counts, c)
			continue
		}
		all := new(branches)
		it, err := src.Iterator(t.dbKey('n', nil), t.dbKey('n'+1, nil))
		if err != nil {
			return nil, nil, err
		}
		for ; it.Valid(); it.Next() {
			key, raw := it.Key(), it.Value()
			c.Bytes += int64(len(key) + len(raw))
			if len(raw) > 0 && raw[0] == 0 { // height 0
				c.Leaves++
				if c.Leaves%4096 == 0 && ctx.Err() != nil {
					return nil, nil, errors.Join(ctx.Err(), it.Close())
				}
				continue
			}
			c.Branches++
			all.add(key[len(key)-hashSize:], raw)
		}
		if err := errors.Join(it.Error(), it.Close()); err != nil {
			return nil, nil, err
		}

		live := make([]bool, len(all.hashes))
		var mark func(hash []byte) error
		mark = func(hash []byte) error {
			i, ok := all.find(hash)
			if !ok {
				return fmt.Errorf("%w: store %q has no branch %X", ErrIncomplete, store.Name, hash)
			}
			n, err := iavlnode.Decode(all.at(i), hash)
			if err != nil {
				return err
			}
			live[i] = true
			if n.Height == 1 {
				return nil
			}
			for _, child := range [][]byte{n.Left, n.Right} {
				// In an AVL tree a branch of height 2 can have a leaf child.
				if _, ok := all.find(child); !ok && n.Height == 2 {
					continue
				}
				if err := mark(child); err != nil {
					return err
				}
			}
			return nil
		}
		if root.Height > 0 {
			if err := mark(t.root); err != nil {
				return nil, nil, err
			}
		}
		kept := new(branches)
		for i, ok := range live {
			if ok {
				kept.add(all.hashes[i][:], all.at(i))
			}
		}
		out.stores[string(t.prefix)] = kept
		c.DeadBranches = c.Branches - int64(len(kept.hashes))
		c.DeadLeaves = c.Leaves - root.Size
		if int64(len(kept.hashes)) != root.Size-1 || c.DeadLeaves < 0 {
			return nil, nil, fmt.Errorf("store %q: %d live branches for %d leaves", store.Name, len(kept.hashes), root.Size)
		}
		counts = append(counts, c)
	}
	return out, counts, nil
}

// aheadSource reads the nodes below each branch before the walk asks for them,
// with at most cap(slots) such reads outstanding. It starts at branches with at
// most maxSize leaves, so what waits in memory is a few small subtrees.
type aheadSource struct {
	Source
	slots   chan struct{}
	maxSize int64
	mu      sync.Mutex
	pending map[string]chan aheadResult
	reads   sync.WaitGroup
}

// wait must return before the source closes. A failed walk leaves reads behind.
func (a *aheadSource) wait() { a.reads.Wait() }

type aheadResult struct {
	raw []byte
	err error
}

func newAheadSource(src Source, reads int, shardRecords int64) *aheadSource {
	return &aheadSource{
		Source: src, slots: make(chan struct{}, reads), maxSize: cmp.Or(shardRecords, defaultShardRecords) / 4,
		pending: map[string]chan aheadResult{},
	}
}

func (a *aheadSource) Get(key []byte) ([]byte, error) {
	prefix, _, ok := nodeHash(key)
	if !ok {
		return a.Source.Get(key)
	}
	a.mu.Lock()
	ready := a.pending[string(key)]
	delete(a.pending, string(key))
	a.mu.Unlock()
	var r aheadResult
	if ready != nil {
		r = <-ready
	} else {
		r.raw, r.err = a.Source.Get(key)
	}
	if r.err == nil && r.raw != nil {
		a.children(prefix, r.raw)
	}
	return r.raw, r.err
}

// children starts reads while there are free slots. It leaves out the leaves
// below a branch of height 1, which the fast index usually proves.
func (a *aheadSource) children(prefix string, raw []byte) {
	height, size, left, right, ok := childHashes(raw)
	if !ok || size > a.maxSize || height < 2 {
		return
	}
	for _, child := range [][]byte{left, right} {
		key := prefix + "n" + string(child)
		a.mu.Lock()
		if a.pending[key] != nil {
			a.mu.Unlock()
			continue
		}
		select {
		case a.slots <- struct{}{}:
		default:
			a.mu.Unlock()
			return
		}
		ready := make(chan aheadResult, 1)
		a.pending[key] = ready
		a.mu.Unlock()
		a.reads.Go(func() {
			raw, err := a.Source.Get([]byte(key))
			<-a.slots
			if err == nil && raw != nil {
				a.children(prefix, raw) // before the walk can use up this node
			}
			ready <- aheadResult{raw, err}
		})
	}
}

// childHashes reads a branch without checking it. The walk checks it on use.
func childHashes(raw []byte) (height, size int64, left, right []byte, ok bool) {
	var version int64
	rest := raw
	for _, field := range []*int64{&height, &size, &version} {
		v, n := binary.Varint(rest)
		if n <= 0 {
			return 0, 0, nil, nil, false
		}
		*field, rest = v, rest[n:]
	}
	if height == 0 {
		return 0, size, nil, nil, false
	}
	if _, rest, ok = iavlnode.CutBytes(rest); !ok {
		return height, size, nil, nil, false
	}
	if left, rest, ok = iavlnode.CutBytes(rest); !ok {
		return height, size, nil, nil, false
	}
	right, _, ok = iavlnode.CutBytes(rest)
	return height, size, left, right, ok
}
