package iavl

import (
	"bytes"
	"fmt"

	dbm "github.com/cometbft/cometbft-db"
)

// Reader opens saved versions of a tree without ever writing to its
// database, unlike MutableTree, whose Load may upgrade the fast index.
type Reader struct {
	ndb *nodeDB
}

// NewReader reads the tree stored in db, caching up to cacheSize nodes.
func NewReader(db dbm.DB, cacheSize int) *Reader {
	return &Reader{ndb: newNodeDB(db, cacheSize, nil)}
}

// Latest returns the newest saved version, or 0 for an empty database.
func (r *Reader) Latest() (int64, error) {
	return r.ndb.getLatestVersion()
}

// Tree returns the saved tree at version.
func (r *Reader) Tree(version int64) (*ImmutableTree, error) {
	rootHash, err := r.ndb.getRoot(version)
	if err != nil {
		return nil, err
	}
	if rootHash == nil {
		return nil, ErrVersionDoesNotExist
	}
	t := &ImmutableTree{ndb: r.ndb, version: version}
	if len(rootHash) > 0 {
		if t.root, err = r.ndb.GetNode(rootHash); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// Records calls fn for every live record of the tree with key >= start, in
// ascending key order, and stops at the first error. A nil start means the
// first key. The latest version streams from the fast index when that index
// is current; other versions walk the tree. fn must not keep key or value.
// Records fails unless it visited exactly the records the tree counts.
func (t *ImmutableTree) Records(start []byte, fn func(key, value []byte) error) error {
	if t.root == nil {
		return nil
	}
	var skipped int64
	if start != nil {
		var err error
		if skipped, _, err = t.GetWithIndex(start); err != nil {
			return err
		}
	}
	fast, err := t.useFastIndex()
	if err != nil {
		return err
	}
	var n int64
	if fast {
		it := NewFastIterator(start, nil, true, t.ndb)
		for ; it.Valid(); it.Next() {
			if err := fn(it.Key(), it.Value()); err != nil {
				it.Close()
				return err
			}
			n++
		}
		if err := it.Error(); err != nil {
			it.Close()
			return err
		}
		if err := it.Close(); err != nil {
			return err
		}
	} else {
		walk := t.root.newTraversal(t, start, nil, true, false, false)
		for {
			node, err := walk.next()
			if err != nil {
				return err
			}
			if node == nil {
				break
			}
			if !node.isLeaf() || bytes.Compare(node.key, start) < 0 {
				continue
			}
			if err := fn(node.key, node.value); err != nil {
				return err
			}
			n++
		}
	}
	if want := t.Size() - skipped; n != want {
		return fmt.Errorf("version %d: visited %d records from the start key, want %d", t.version, n, want)
	}
	return nil
}

// useFastIndex reports whether the fast index holds exactly this version.
func (t *ImmutableTree) useFastIndex() (bool, error) {
	if !t.ndb.hasUpgradedToFastStorage() {
		return false, nil
	}
	stale, err := t.ndb.shouldForceFastStorageUpgrade()
	if err != nil || stale {
		return false, err
	}
	latest, err := t.ndb.getLatestVersion()
	return t.version == latest, err
}

// Change is the state a key had in the older tree of a diff: its value, or
// Existed false when the newer tree added the key.
type Change struct {
	Key     []byte
	Value   []byte
	Existed bool
}

// Changes calls fn, in ascending key order, for every key whose state
// differs between old and newer, with the key's state in old. Subtrees with
// equal hashes are skipped without being read, so the cost follows the
// size of the difference, not the size of the trees.
func Changes(old, newer *ImmutableTree, fn func(Change) error) error {
	// Each stack holds unvisited subtrees, smallest keys on top.
	var a, b []*Node
	if old.root != nil {
		a = append(a, old.root)
	}
	if newer.root != nil {
		b = append(b, newer.root)
	}
	top := func(s []*Node) *Node {
		if len(s) == 0 {
			return nil
		}
		return s[len(s)-1]
	}
	split := func(s []*Node, t *ImmutableTree) ([]*Node, error) {
		n := s[len(s)-1]
		l, err := n.getLeftNode(t)
		if err != nil {
			return nil, err
		}
		r, err := n.getRightNode(t)
		if err != nil {
			return nil, err
		}
		return append(s[:len(s)-1], r, l), nil
	}
	var err error
	for len(a)+len(b) > 0 {
		x, y := top(a), top(b)
		switch {
		case x != nil && y != nil && len(x.hash) > 0 && bytes.Equal(x.hash, y.hash):
			a, b = a[:len(a)-1], b[:len(b)-1]
		case x != nil && !x.isLeaf() && (y == nil || x.subtreeHeight >= y.subtreeHeight):
			a, err = split(a, old)
		case y != nil && !y.isLeaf():
			b, err = split(b, newer)
		case y == nil || x != nil && bytes.Compare(x.key, y.key) < 0:
			err = fn(Change{Key: x.key, Value: x.value, Existed: true})
			a = a[:len(a)-1]
		case x == nil || bytes.Compare(y.key, x.key) < 0:
			err = fn(Change{Key: y.key})
			b = b[:len(b)-1]
		default:
			if !bytes.Equal(x.value, y.value) {
				err = fn(Change{Key: x.key, Value: x.value, Existed: true})
			}
			a, b = a[:len(a)-1], b[:len(b)-1]
		}
		if err != nil {
			return err
		}
	}
	return nil
}
