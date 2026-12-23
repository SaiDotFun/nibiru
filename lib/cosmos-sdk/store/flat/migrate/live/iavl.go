package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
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
func (t *tree) node(hash []byte) (iavlnode.Node, error) {
	raw, err := t.src.Get(t.dbKey('n', hash))
	if err != nil {
		return iavlnode.Node{}, fmt.Errorf("store %q: read node %X: %w", t.store, hash, err)
	}
	if raw == nil {
		return iavlnode.Node{}, fmt.Errorf("store %q: node %X is missing; was height %d pruned?",
			t.store, hash, t.version)
	}
	n, err := iavlnode.Decode(raw, hash)
	if err != nil {
		return iavlnode.Node{}, fmt.Errorf("store %q at height %d: %w", t.store, t.version, err)
	}
	return n, nil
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
		if n.Size <= limit || n.Height == 0 {
			out = append(out, shard{tree: t, hash: hash, size: n.Size, start: start, end: end})
			return nil
		}
		// A branch's key is the smallest key on its right side.
		if err := cut(n.Left, start, n.Key); err != nil {
			return err
		}
		return cut(n.Right, n.Key, end)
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
		if n.Height == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			return visit(n.Key, n.Value)
		}
		if err := down(n.Left); err != nil {
			return err
		}
		return down(n.Right)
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
		value, rest, ok := iavlnode.CutBytes(raw[w:])
		if !ok || len(rest) != 0 {
			return fmt.Errorf("%w: store %q fast index at %X", flat.ErrCorrupt, s.store, key)
		}
		if err := visit(key, value); err != nil {
			return err
		}
	}
	return it.Error()
}
