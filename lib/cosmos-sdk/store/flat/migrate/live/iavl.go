package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	levelerrors "github.com/syndtr/goleveldb/leveldb/errors"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"golang.org/x/sync/errgroup"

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

// IsSourceCorruption distinguishes damaged tables from transient I/O errors.
func IsSourceCorruption(err error) bool {
	var block *levelerrors.ErrCorrupted
	var file *storage.ErrCorrupted
	return pebble.IsCorruptionError(err) || errors.As(err, &block) || errors.As(err, &file)
}

// openTree finds the store's root at version and requires it to equal the hash
// recorded in the commit info.
func openTree(src Source, store string, version int64, want []byte) (*tree, error) {
	t := &tree{src: src, store: store, prefix: []byte("s/k:" + store + "/"), version: version}
	root, err := src.Get(t.dbKey('r', binary.BigEndian.AppendUint64(nil, uint64(version))))
	if err != nil {
		if IsSourceCorruption(err) {
			err = fmt.Errorf("%w: %w", errBadNode, err)
		}
		return nil, fmt.Errorf("store %q: read root: %w", store, err)
	}
	if root == nil {
		return nil, fmt.Errorf("%w: %w: store %q has no IAVL root at height %d", errBadNode, ErrIncomplete, store, version)
	}
	got := root
	if len(root) == 0 {
		empty := sha256.Sum256(nil)
		got = empty[:]
	} else {
		t.root = root
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("%w: %w: store %q root at height %d is %X, commit info has %X",
			errBadNode, flat.ErrCorrupt, store, version, got, want)
	}
	return t, nil
}

var errBadNode = errors.New("unreadable IAVL node")

// IsBadNode distinguishes missing or corrupt source nodes from transient I/O.
func IsBadNode(err error) bool { return errors.Is(err, errBadNode) }

// node reads the node named by hash and checks that its content has that hash.
func (t *tree) node(hash []byte) (iavlnode.Node, error) {
	raw, err := t.src.Get(t.dbKey('n', hash))
	if err != nil {
		if IsSourceCorruption(err) {
			err = fmt.Errorf("%w: %w", errBadNode, err)
		}
		return iavlnode.Node{}, fmt.Errorf("store %q: read node %X: %w", t.store, hash, err)
	}
	if raw == nil {
		return iavlnode.Node{}, fmt.Errorf("%w: %w: store %q at height %d has no node %X", errBadNode,
			ErrIncomplete, t.store, t.version, hash)
	}
	n, err := iavlnode.Decode(raw, hash)
	if err != nil {
		return iavlnode.Node{}, fmt.Errorf("%w: store %q at height %d: %w", errBadNode, t.store, t.version, err)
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
	root       iavlnode.Node // the node at hash, already checked
	size       int64
	start, end []byte
}

// shards cuts the tree into subtrees of at most limit records. It also returns
// how many records the root commits to.
func (t *tree) shards(limit int64) ([]shard, int64, error) {
	return t.split(context.Background(), limit, nil, nil)
}

// On resume, keep a proven parent intact. Its summary cannot be split among children.
func (t *tree) split(ctx context.Context, limit int64, dst dbm.DB, workers *errgroup.Group) ([]shard, int64, error) {
	if t.root == nil {
		return nil, 0, nil
	}
	var total int64
	var out []shard
	var cut func(out *[]shard, hash, start, end []byte) error
	cut = func(out *[]shard, hash, start, end []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := t.node(hash)
		if err != nil {
			return err
		}
		if start == nil && end == nil {
			total = n.Size
		}
		s := shard{tree: t, hash: hash, root: n, size: n.Size, start: start, end: end}
		keep := n.Size <= limit || n.Height == 0
		if !keep && dst != nil && n.Size <= defaultShardRecords {
			j := job{shard: s}
			if err := j.load(dst); err != nil {
				return copyRead(t.store, err)
			}
			keep = j.state >= stateCopied
		}
		if keep {
			*out = append(*out, s)
			return nil
		}
		// A branch's key is the smallest key on its right side.
		// Never wait for a free worker while holding one. If the pool
		// is full, continue in order on this goroutine.
		if workers != nil {
			var right []shard
			done := make(chan error, 1)
			if workers.TryGo(func() error {
				done <- cut(&right, n.Right, n.Key, end)
				return nil
			}) {
				leftErr := cut(out, n.Left, start, n.Key)
				if err := errors.Join(leftErr, <-done); err != nil {
					return err
				}
				*out = append(*out, right...)
				return nil
			}
		}
		if err := cut(out, n.Left, start, n.Key); err != nil {
			return err
		}
		return cut(out, n.Right, n.Key, end)
	}
	if err := cut(&out, t.root, nil, nil); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// walk visits the shard's records in key order through the tree, with every
// node checked against its hash. What it yields is therefore exactly what the
// chain committed to. It reads each node once.
func (s shard) walk(ctx context.Context, visit func(key, value []byte) error) error {
	return s.walkUnless(ctx, nil, nil, visit)
}

// walkUnless starts at the inclusive lower bound start. When known is set,
// it offers the hash of a leaf to known before
// reading it. If known reports true, that record is not visited. Only leaves
// below a branch of height 1 are offered, which is most of them.
func (s shard) walkUnless(
	ctx context.Context, start []byte, known func(hash []byte) (bool, error), visit func(key, value []byte) error,
) error {
	var down func(n iavlnode.Node) error
	down = func(n iavlnode.Node) error {
		if n.Height == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if bytes.Compare(n.Key, start) < 0 {
				return nil
			}
			return visit(n.Key, n.Value)
		}
		for side, hash := range [][]byte{n.Left, n.Right} {
			// The branch key is the minimum of the right subtree.
			if side == 0 && start != nil && bytes.Compare(n.Key, start) <= 0 {
				continue
			}
			if n.Height == 1 && known != nil {
				if ok, err := known(hash); err != nil {
					return err
				} else if ok {
					continue
				}
			}
			child, err := s.node(hash)
			if err != nil {
				return err
			}
			if err := down(child); err != nil {
				return err
			}
		}
		return nil
	}
	return down(s.root)
}

// walkProven is walk without most of the leaf reads. The fast index holds the
// one field that a leaf's hash needs beyond the record, its version. If an entry
// hashes to what the leaf's parent commits to, it is that leaf. Any other entry,
// a gap or a read error in the index costs a read of the leaf and nothing more,
// so the index needs no trust.
func (s shard) walkProven(ctx context.Context, visit func(key, value []byte) error) error {
	fast, err := s.fastIndex()
	if err != nil {
		return err
	}
	if fast == nil {
		return s.walk(ctx, visit)
	}
	defer fast.Close()
	var last []byte // the last key that the tree supplied
	return s.walkUnless(ctx, nil, func(hash []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for ; fast.Valid(); fast.Next() {
			key, version, value, ok := s.fastEntry(fast)
			if last != nil && bytes.Compare(key, last) <= 0 {
				continue
			}
			if !ok {
				return false, nil
			}
			if sum := iavlnode.LeafHash(version, key, value); !bytes.Equal(sum[:], hash) {
				return false, nil
			}
			fast.Next()
			return true, visit(key, value)
		}
		return false, nil
	}, func(key, value []byte) error {
		last = bytes.Clone(key)
		return visit(key, value)
	})
}

// fastIndex iterates over the shard's entries in the store's fast index, or
// returns nil if the index does not describe this version.
func (s shard) fastIndex() (dbm.Iterator, error) {
	end := s.dbKey('f'+1, nil)
	if s.end != nil {
		end = s.dbKey('f', s.end)
	}
	it, err := s.src.Iterator(s.dbKey('f', s.start), end)
	if err != nil {
		return nil, err
	}
	// The iterator is pinned already. The index only moves forward and had
	// reached this version before the commit info was written, so reading the
	// marker now shows whether the pinned view is still at this version.
	marker, err := s.src.Get(s.dbKey('m', []byte("storage_version")))
	if err != nil {
		return nil, errors.Join(err, it.Close())
	}
	format, version, _ := strings.Cut(string(marker), "-")
	if format < "1.1.0" || version != strconv.FormatInt(s.version, 10) {
		return nil, it.Close()
	}
	return it, nil
}

// fastEntry decodes the current entry: a key, and the version and value of its
// last write. The key is valid even if the rest is not.
func (s shard) fastEntry(it dbm.Iterator) (key []byte, version int64, value []byte, ok bool) {
	key = it.Key()[len(s.prefix)+1:]
	raw := it.Value()
	version, w := binary.Varint(raw)
	if w <= 0 {
		return key, 0, nil, false
	}
	value, rest, ok := iavlnode.CutBytes(raw[w:])
	return key, version, value, ok && len(rest) == 0
}
