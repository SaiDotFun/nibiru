package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Source is the read side of an application database. Import takes this
// instead of a full database, so it has no way to write to the source.
type Source interface {
	Get(key []byte) ([]byte, error)
	Iterator(start, end []byte) (dbm.Iterator, error)
}

// tree reads one store's IAVL v0.20 records at one version straight from the
// database. It does not use the IAVL library: checking every node against the
// hash that names it needs the raw bytes, and this package has to keep working
// after that library is removed.
type tree struct {
	src     Source
	store   string
	prefix  []byte // "s/k:<store>/"
	version int64
	root    []byte // nil when the store is empty
}

// node is one decoded tree node. Only leaves have a value.
type node struct {
	height      int64
	size        int64
	key         []byte
	value       []byte
	left, right []byte
}

func (t *tree) dbKey(kind byte, key []byte) []byte {
	out := make([]byte, 0, len(t.prefix)+1+len(key))
	out = append(append(out, t.prefix...), kind)
	return append(out, key...)
}

// openTree finds the store's root at version and requires it to equal the hash
// recorded in the commit info.
func openTree(src Source, store string, version int64, want []byte) (*tree, error) {
	t := &tree{src: src, store: store, prefix: []byte("s/k:" + store + "/"), version: version}
	root, err := src.Get(t.dbKey('r', binary.BigEndian.AppendUint64(nil, uint64(version))))
	if err != nil {
		return nil, fmt.Errorf("store %q: read root: %w", store, err)
	}
	if root == nil {
		return nil, fmt.Errorf("store %q: the source has no IAVL root at height %d", store, version)
	}
	got := root
	if len(root) == 0 {
		empty := sha256.Sum256(nil)
		got = empty[:]
	} else {
		t.root = root
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("%w: store %q root at height %d is %X, commit info has %X",
			flat.ErrCorrupt, store, version, got, want)
	}
	return t, nil
}

// node reads the node named by hash and checks that its content has that hash.
func (t *tree) node(hash []byte) (node, error) {
	raw, err := t.src.Get(t.dbKey('n', hash))
	if err != nil {
		return node{}, fmt.Errorf("store %q: read node %X: %w", t.store, hash, err)
	}
	if raw == nil {
		return node{}, fmt.Errorf("store %q: node %X is missing; was height %d pruned?",
			t.store, hash, t.version)
	}
	n, sum, ok := decodeNode(raw)
	if !ok || !bytes.Equal(sum[:], hash) {
		return node{}, fmt.Errorf("%w: store %q node %X does not match its hash",
			flat.ErrCorrupt, t.store, hash)
	}
	return n, nil
}

// decodeNode parses a stored node and computes its hash. The stored form is
// varint(height) varint(size) varint(version) bytes(key), then bytes(value) for
// a leaf or bytes(left) bytes(right) for a branch. The hash covers the same
// fields, except that a leaf's value is replaced by its SHA-256 and a branch's
// key is left out.
func decodeNode(raw []byte) (n node, sum [32]byte, ok bool) {
	rest := raw
	var version int64
	for _, field := range []*int64{&n.height, &n.size, &version} {
		v, w := binary.Varint(rest)
		if w <= 0 {
			return n, sum, false
		}
		*field, rest = v, rest[w:]
	}
	preimage := append(make([]byte, 0, 128), raw[:len(raw)-len(rest)]...)
	if n.key, rest, ok = cutBytes(rest); !ok || n.height < 0 || n.height > math.MaxInt8 {
		return n, sum, false
	}
	if n.height == 0 {
		if n.value, rest, ok = cutBytes(rest); !ok || n.size != 1 {
			return n, sum, false
		}
		valueHash := sha256.Sum256(n.value)
		preimage = appendBytes(appendBytes(preimage, n.key), valueHash[:])
	} else {
		if n.left, rest, ok = cutBytes(rest); !ok {
			return n, sum, false
		}
		if n.right, rest, ok = cutBytes(rest); !ok {
			return n, sum, false
		}
		preimage = appendBytes(appendBytes(preimage, n.left), n.right)
	}
	return n, sha256.Sum256(preimage), len(rest) == 0
}

func appendBytes(dst, b []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(b))), b...)
}

// cutBytes splits a length-prefixed field off src without copying it.
func cutBytes(src []byte) (field, rest []byte, ok bool) {
	size, w := binary.Uvarint(src)
	if w <= 0 || size > uint64(len(src)-w) {
		return nil, nil, false
	}
	end := w + int(size)
	return src[w:end:end], src[end:], true
}

// shard is a subtree: the records of one store with start <= key < end, where
// nil means unbounded. The shards of a store cover its whole key space without
// overlap, and depend only on the tree, so a restarted import finds the same
// ones.
type shard struct {
	*tree
	hash       []byte
	size       int64
	start, end []byte
}

// shards cuts the tree into subtrees of at most limit records.
func (t *tree) shards(limit int64) ([]shard, error) {
	if t.root == nil {
		return nil, nil
	}
	var out []shard
	var cut func(hash, start, end []byte) error
	cut = func(hash, start, end []byte) error {
		n, err := t.node(hash)
		if err != nil {
			return err
		}
		if n.size <= limit || n.height == 0 {
			out = append(out, shard{tree: t, hash: hash, size: n.size, start: start, end: end})
			return nil
		}
		// A branch's key is the smallest key on its right side.
		if err := cut(n.left, start, n.key); err != nil {
			return err
		}
		return cut(n.right, n.key, end)
	}
	if err := cut(t.root, nil, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// walk visits the shard's records in key order through the tree, with every
// node checked against its hash. What it yields is therefore exactly what the
// chain committed to.
func (s shard) walk(ctx context.Context, visit func(key, value []byte) error) error {
	var down func(hash []byte) error
	down = func(hash []byte) error {
		n, err := s.node(hash)
		if err != nil {
			return err
		}
		if n.height == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			return visit(n.key, n.value)
		}
		if err := down(n.left); err != nil {
			return err
		}
		return down(n.right)
	}
	return down(s.hash)
}

// scan visits the shard's records in key order by the quickest route: the
// store's fast index when it describes this version, otherwise the tree. The
// fast index is not covered by any hash, so callers must verify the result.
func (s shard) scan(ctx context.Context, visit func(key, value []byte) error) error {
	end := s.dbKey('f'+1, nil)
	if s.end != nil {
		end = s.dbKey('f', s.end)
	}
	it, err := s.src.Iterator(s.dbKey('f', s.start), end)
	if err != nil {
		return err
	}
	defer it.Close()
	// The iterator is pinned already. The index only moves forward and had
	// reached this version before the commit info was written, so reading the
	// marker now shows whether the pinned view is still at this version.
	marker, err := s.src.Get(s.dbKey('m', []byte("storage_version")))
	if err != nil {
		return err
	}
	format, version, _ := strings.Cut(string(marker), "-")
	if format < "1.1.0" || version != strconv.FormatInt(s.version, 10) {
		return s.walk(ctx, visit)
	}
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, raw := it.Key()[len(s.prefix)+1:], it.Value()
		_, w := binary.Varint(raw) // version of the last write
		if w <= 0 {
			return fmt.Errorf("%w: store %q fast index at %X", flat.ErrCorrupt, s.store, key)
		}
		value, rest, ok := cutBytes(raw[w:])
		if !ok || len(rest) != 0 {
			return fmt.Errorf("%w: store %q fast index at %X", flat.ErrCorrupt, s.store, key)
		}
		if err := visit(key, value); err != nil {
			return err
		}
	}
	return it.Error()
}
