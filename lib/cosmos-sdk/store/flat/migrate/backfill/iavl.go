package backfill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync/atomic"

	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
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

// node is an IAVL v0.20 node. A leaf has height 0.
type node struct {
	height      int64
	key, value  []byte // leaves only
	left, right hash   // inner nodes only
}

// tree is one store's root at one height.
type tree struct {
	store  string
	height int64
	root   hash
}

type reader struct {
	src     Source
	limiter *rate.Limiter
	cache   *lru.Cache[hash, *node]
	lookups atomic.Int64
}

func newReader(src Source, limiter *rate.Limiter) (*reader, error) {
	cache, err := lru.New[hash, *node](cachedNodes)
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
func (r *reader) node(ctx context.Context, t tree, h hash) (*node, error) {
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
	n, err := decodeNode(bz, h)
	if err != nil {
		return nil, fmt.Errorf("store %q at height %d: %w", t.store, t.height, err)
	}
	if len(n.value) <= maxCachedValue {
		r.cache.Add(h, n)
	}
	return n, nil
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

// decodeNode parses a stored node and recomputes its hash. IAVL hashes the
// three header varints, then either the length-prefixed key and value hash of
// a leaf or the length-prefixed child hashes of an inner node.
func decodeNode(bz []byte, want hash) (*node, error) {
	corrupt := fmt.Errorf("%w: IAVL node %x", flat.ErrCorrupt, want)
	n := &node{}
	rest := bz
	for i := 0; i < 3; i++ { // height, size, version
		v, size := binary.Varint(rest)
		if size <= 0 {
			return nil, corrupt
		}
		if i == 0 {
			n.height = v
		}
		rest = rest[size:]
	}
	preimage := append([]byte{}, bz[:len(bz)-len(rest)]...)
	key, body, ok := cutBytes(rest)
	if !ok {
		return nil, corrupt
	}
	first, tail, ok := cutBytes(body)
	if !ok {
		return nil, corrupt
	}
	if n.height == 0 {
		if len(tail) != 0 {
			return nil, corrupt
		}
		n.key, n.value = key, first
		sum := sha256.Sum256(first)
		preimage = append(preimage, rest[:len(rest)-len(body)]...)
		preimage = append(preimage, byte(len(sum)))
		preimage = append(preimage, sum[:]...)
	} else {
		second, tail, ok := cutBytes(tail)
		if !ok || len(tail) != 0 || len(first) != len(hash{}) || len(second) != len(hash{}) {
			return nil, corrupt
		}
		n.left, n.right = hash(first), hash(second)
		preimage = append(preimage, body...)
	}
	if sha256.Sum256(preimage) != want {
		return nil, corrupt
	}
	return n, nil
}

func cutBytes(bz []byte) (field, rest []byte, ok bool) {
	size, n := binary.Uvarint(bz)
	if n <= 0 || size > uint64(len(bz)-n) {
		return nil, nil, false
	}
	end := n + int(size)
	return bz[n:end:end], bz[end:], true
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

func (p *pending) split(n *node) {
	p.pop()
	p.stack = append(p.stack, n.right, n.left)
}

func (p *pending) front(ctx context.Context, r *reader) (*node, error) {
	if len(p.stack) == 0 {
		return nil, nil
	}
	return r.node(ctx, p.tree, p.stack[len(p.stack)-1])
}

// diff emits, in key order, the state in older of every key whose state
// differs in newer. Equal hashes mean equal subtrees, which are skipped
// without being read. Rotations can hide a shared subtree, which costs extra
// reads but never a change.
func (r *reader) diff(
	ctx context.Context, older, newer tree, emit func(key []byte, old flat.Value) error,
) error {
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
		case x != nil && x.height > 0 && (y == nil || x.height >= y.height):
			a.split(x)
		case y != nil && y.height > 0:
			b.split(y)
		case y == nil || x != nil && bytes.Compare(x.key, y.key) < 0:
			err = emit(x.key, flat.Value{Present: true, Bytes: x.value})
			a.pop()
		case x == nil || bytes.Compare(y.key, x.key) < 0:
			err = emit(y.key, flat.Value{})
			b.pop()
		default:
			// IAVL gives a rewritten leaf a new hash even for the same value.
			if !bytes.Equal(x.value, y.value) {
				err = emit(x.key, flat.Value{Present: true, Bytes: x.value})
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
