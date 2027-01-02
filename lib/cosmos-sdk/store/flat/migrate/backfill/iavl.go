package backfill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
	"sync/atomic"

	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const (
	cachedNodes = 1 << 16
	// Larger leaves are read again instead of filling the cache.
	maxCachedValue = 4 << 10
)

// Source reads the raw records of an IAVL application.db written by rootmulti.
// Get returns nil for a missing key. A cometbft-db DB satisfies it.
type Source interface {
	Get(key []byte) ([]byte, error)
}

type hash [sha256.Size]byte

// emptyTree is the root hash IAVL reports for a store without keys.
var emptyTree = hash(sha256.Sum256(nil))

// tree is one store's root at one height.
type tree struct {
	store  string
	height int64
	root   hash
}

type reader struct {
	src     Source
	limiter *rate.Limiter
	cache   *lru.Cache[hash, *iavlnode.Node]
	lookups atomic.Int64
}

func newReader(src Source, limiter *rate.Limiter) (*reader, error) {
	cache, err := lru.New[hash, *iavlnode.Node](cachedNodes)
	return &reader{src: src, limiter: limiter, cache: cache}, err
}

// wait charges one unit of I/O to the limiter.
func (r *reader) wait(ctx context.Context) error {
	if r.limiter == nil {
		return ctx.Err()
	}
	return r.limiter.Wait(ctx)
}

func (r *reader) get(ctx context.Context, key []byte) ([]byte, error) {
	if err := r.wait(ctx); err != nil {
		return nil, err
	}
	r.lookups.Add(1)
	return r.src.Get(key)
}

// commit is a height's commit info and the root hash it gives each IAVL store.
type commit struct {
	raw   []byte
	roots map[string]hash
}

func (r *reader) commit(ctx context.Context, height int64) (*commit, error) {
	bz, err := r.get(ctx, []byte(fmt.Sprintf("s/%d", height)))
	if err != nil {
		return nil, err
	}
	if bz == nil {
		return nil, fmt.Errorf("%w: no commit info at height %d", ErrSourcePruned, height)
	}
	var info types.CommitInfo
	if err := info.Unmarshal(bz); err != nil {
		return nil, fmt.Errorf("%w: commit info at height %d: %v", flat.ErrCorrupt, height, err)
	}
	if info.Version != height {
		return nil, fmt.Errorf(
			"%w: commit info at height %d has version %d", flat.ErrCorrupt, height, info.Version)
	}
	roots := make(map[string]hash, len(info.StoreInfos))
	for _, s := range info.StoreInfos {
		if s.CommitId.Version == 0 && len(s.CommitId.Hash) == 0 {
			continue // Older binaries listed memory stores, which have no state.
		}
		_, duplicate := roots[s.Name]
		if duplicate || s.CommitId.Version != height || len(s.CommitId.Hash) != len(hash{}) {
			return nil, fmt.Errorf(
				"%w: commit info of store %q at height %d", flat.ErrCorrupt, s.Name, height)
		}
		roots[s.Name] = hash(s.CommitId.Hash)
	}
	return &commit{raw: bz, roots: roots}, nil
}

// node loads a node of t and checks it against its hash. Trees whose root is
// the committed one are therefore verified as far as they are read.
func (r *reader) node(ctx context.Context, t tree, h hash) (*iavlnode.Node, error) {
	if n, ok := r.cache.Get(h); ok {
		return n, nil
	}
	key := append([]byte("s/k:"+t.store+"/n"), h[:]...)
	bz, err := r.get(ctx, key)
	if err != nil {
		return nil, err
	}
	if bz == nil {
		return nil, r.missing(ctx, t, h)
	}
	n, err := iavlnode.Decode(bz, h[:])
	if err != nil {
		return nil, fmt.Errorf("store %q at height %d: %w", t.store, t.height, err)
	}
	if len(n.Value) <= maxCachedValue {
		r.cache.Add(h, &n)
	}
	return &n, nil
}

// missing explains an absent node. IAVL deletes a version's root record in the
// same batch as the nodes only that version used, so a remaining root record
// means the source is damaged.
func (r *reader) missing(ctx context.Context, t tree, h hash) error {
	key := binary.BigEndian.AppendUint64([]byte("s/k:"+t.store+"/r"), uint64(t.height))
	root, err := r.get(ctx, key)
	if err != nil {
		return err
	}
	if root == nil {
		return fmt.Errorf("%w: store %q at height %d", ErrSourcePruned, t.store, t.height)
	}
	return fmt.Errorf(
		"%w: store %q at height %d has no node %x", flat.ErrCorrupt, t.store, t.height, h)
}

// pending holds a tree's unvisited subtrees, smallest keys last. Nodes are
// loaded only when they reach the front and differ from the other tree's.
type pending struct {
	tree
	stack []hash
}

func newPending(t tree) *pending {
	p := &pending{tree: t}
	if t.root != emptyTree {
		p.stack = append(p.stack, t.root)
	}
	return p
}

func (p *pending) pop() { p.stack = p.stack[:len(p.stack)-1] }

func (p *pending) split(n *iavlnode.Node) {
	p.pop()
	p.stack = append(p.stack, hash(n.Right), hash(n.Left))
}

func (p *pending) front(ctx context.Context, r *reader) (*iavlnode.Node, error) {
	if len(p.stack) == 0 {
		return nil, nil
	}
	return r.node(ctx, p.tree, p.stack[len(p.stack)-1])
}

// diff emits, in key order, both states of every key whose state differs. Equal hashes mean equal subtrees, which are skipped
// without being read. Rotations can hide a shared subtree, which costs extra
// reads but never a change.
func (r *reader) diff(
	ctx context.Context, older, newer tree, emit func(key []byte, before, after flat.Value) error,
) error {
	value := func(n *iavlnode.Node) flat.Value { return flat.Value{Present: true, Bytes: n.Value} }
	a, b := newPending(older), newPending(newer)
	for len(a.stack)+len(b.stack) > 0 {
		if len(a.stack) > 0 && len(b.stack) > 0 &&
			a.stack[len(a.stack)-1] == b.stack[len(b.stack)-1] {
			a.pop()
			b.pop()
			continue
		}
		x, err := a.front(ctx, r)
		if err != nil {
			return err
		}
		y, err := b.front(ctx, r)
		if err != nil {
			return err
		}
		switch {
		case x != nil && x.Height > 0 && (y == nil || x.Height >= y.Height):
			a.split(x)
		case y != nil && y.Height > 0:
			b.split(y)
		case y == nil || x != nil && bytes.Compare(x.Key, y.Key) < 0:
			err = emit(x.Key, value(x), flat.Value{})
			a.pop()
		case x == nil || bytes.Compare(y.Key, x.Key) < 0:
			err = emit(y.Key, flat.Value{}, value(y))
			b.pop()
		default:
			// IAVL gives a rewritten leaf a new hash even for the same value.
			if !bytes.Equal(x.Value, y.Value) {
				err = emit(x.Key, value(x), value(y))
			}
			a.pop()
			b.pop()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// changes emits what block h changed in every store, ascending by store and key.
func (r *reader) changes(ctx context.Context, h int64, older, newer map[string]hash, emit EmitChange) error {
	var stores []string
	for name := range older {
		stores = append(stores, name)
	}
	for name := range newer {
		if _, ok := older[name]; !ok {
			stores = append(stores, name)
		}
	}
	sort.Strings(stores)
	for _, name := range stores {
		// An upgrade adds and removes stores. Outside its life a store is empty.
		a, ok := older[name]
		if !ok {
			a = emptyTree
		}
		b, ok := newer[name]
		if !ok {
			b = emptyTree
		}
		if err := r.diff(ctx, tree{name, h - 1, a}, tree{name, h, b},
			func(key []byte, before, after flat.Value) error { return emit(name, key, before, after) },
		); err != nil {
			return err
		}
	}
	return nil
}

// EmitChange receives a key with its state before and after a block. It must
// not modify the slices.
type EmitChange func(store string, key []byte, before, after flat.Value) error

// Differ reads the changes of single blocks from an IAVL application database.
// It keeps recently read nodes, so use one for consecutive heights. It is safe
// for concurrent use.
type Differ struct{ reader *reader }

// NewDiffer returns a Differ. limiter, if set, is charged one token per read.
func NewDiffer(src Source, limiter *rate.Limiter) (*Differ, error) {
	r, err := newReader(src, limiter)
	return &Differ{r}, err
}

// Changes emits the net changes of block height, ascending by store and key. A
// key that was written with its old value is not one. It returns ErrSourcePruned
// if the source lacks height or the height before it, maybe after some changes
// have been emitted. Block 1 has no height before it, so it is refused too.
func (d *Differ) Changes(ctx context.Context, height int64, emit EmitChange) error {
	older, err := d.reader.commit(ctx, height-1)
	if err != nil {
		return err
	}
	newer, err := d.reader.commit(ctx, height)
	if err != nil {
		return err
	}
	return d.reader.changes(ctx, height, older.roots, newer.roots, emit)
}
