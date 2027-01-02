// Package iavlnode decodes the tree nodes that IAVL v0.20 stores, without the
// IAVL library, and checks each against the hash it is stored under.
package iavlnode

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Node is a leaf (Height 0, with a Value) or a branch (with Left and Right
// hashes). Its slices share memory with the decoded bytes.
type Node struct {
	Height int64
	Size   int64 // leaves below and including this node
	// Version is the height that wrote the node. A tree that has the node at a
	// later height has had it at every height since.
	Version int64
	// Key is the leaf's key, or the smallest key right of a branch. The hash
	// does not cover a branch's key.
	Key         []byte
	Value       []byte
	Left, Right []byte
}

// Decode parses raw and requires its hash to be want. The stored form is
// varint(height) varint(size) varint(version) bytes(key), then bytes(value) for
// a leaf or bytes(left) bytes(right) for a branch. The hash covers the same
// fields, except that a leaf's value is replaced by its SHA-256 and a branch's
// key is left out.
func Decode(raw, want []byte) (Node, error) {
	n, sum, ok := decode(raw)
	if !ok || !bytes.Equal(sum[:], want) {
		return Node{}, fmt.Errorf("%w: IAVL node %X does not match its hash", flat.ErrCorrupt, want)
	}
	return n, nil
}

func decode(raw []byte) (n Node, sum [sha256.Size]byte, ok bool) {
	rest := raw
	for _, field := range []*int64{&n.Height, &n.Size, &n.Version} {
		v, w := binary.Varint(rest)
		if w <= 0 {
			return n, sum, false
		}
		*field, rest = v, rest[w:]
	}
	preimage := append(make([]byte, 0, 128), raw[:len(raw)-len(rest)]...)
	if n.Key, rest, ok = CutBytes(rest); !ok || n.Height < 0 || n.Height > math.MaxInt8 {
		return n, sum, false
	}
	if n.Height == 0 {
		if n.Value, rest, ok = CutBytes(rest); !ok || n.Size != 1 {
			return n, sum, false
		}
		valueHash := sha256.Sum256(n.Value)
		preimage = appendBytes(appendBytes(preimage, n.Key), valueHash[:])
	} else {
		if n.Left, rest, ok = CutBytes(rest); !ok || len(n.Left) != sha256.Size {
			return n, sum, false
		}
		if n.Right, rest, ok = CutBytes(rest); !ok || len(n.Right) != sha256.Size {
			return n, sum, false
		}
		preimage = appendBytes(appendBytes(preimage, n.Left), n.Right)
	}
	return n, sha256.Sum256(preimage), len(rest) == 0
}

// LeafHash is the hash of the leaf that holds a record last written at version.
func LeafHash(version int64, key, value []byte) [sha256.Size]byte {
	preimage := binary.AppendVarint(make([]byte, 0, 128), 0) // height
	preimage = binary.AppendVarint(preimage, 1)              // size
	preimage = binary.AppendVarint(preimage, version)
	valueHash := sha256.Sum256(value)
	return sha256.Sum256(appendBytes(appendBytes(preimage, key), valueHash[:]))
}

func appendBytes(dst, b []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(b))), b...)
}

// CutBytes splits a length-prefixed field off src without copying it.
func CutBytes(src []byte) (field, rest []byte, ok bool) {
	size, w := binary.Uvarint(src)
	if w <= 0 || size > uint64(len(src)-w) {
		return nil, nil, false
	}
	end := w + int(size)
	return src[w:end:end], src[end:], true
}
