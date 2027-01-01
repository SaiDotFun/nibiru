// Package journal records the net writes of every committed block while a flat
// store is being built beside a live IAVL store, and replays them in order.
//
// The journal lives in its own Pebble directory, so an import that is busy
// compacting the flat store does not delay the block that is being committed.
package journal

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

const entryVersion byte = 1

// Write is the last write to one key in a block. A deletion has
// New.Present=false. A write that leaves the value unchanged is kept.
type Write struct {
	Key []byte
	New flat.Value
}

// StoreWrites holds one store's writes in ascending key order. Stores without
// writes are listed too, so a change in the set of stores is visible.
type StoreWrites struct {
	Store  string
	Writes []Write
}

// Entry is one committed block. Header names the parent block
// (LastBlockId.Hash) and the app hash the block was executed on (AppHash).
type Entry struct {
	Header    tmproto.Header
	BlockHash []byte
	Root      []byte        // app hash after the block
	Stores    []StoreWrites // ascending store name
}

// Height is the block's height.
func (e Entry) Height() int64 { return e.Header.Height }

// identity drops the writes and keeps what the next entry is checked against.
func (e Entry) identity() Entry {
	stores := make([]StoreWrites, len(e.Stores))
	for i, s := range e.Stores {
		stores[i].Store = s.Store
	}
	e.Stores = stores
	return e
}

// parent is the identity of the block before e, as e's own header states it.
func (e Entry) parent() Entry {
	p := e.identity()
	p.Header = tmproto.Header{Height: e.Height() - 1}
	p.BlockHash = e.Header.LastBlockId.Hash
	p.Root = e.Header.AppHash
	return p
}

// follows reports why e is not the block directly after prev.
func (e Entry) follows(prev Entry) error {
	switch {
	case e.Height() != prev.Height()+1:
		return fmt.Errorf("%w: height %d after %d", ErrGap, e.Height(), prev.Height())
	case !bytes.Equal(e.Header.LastBlockId.Hash, prev.BlockHash):
		return fmt.Errorf("%w: block %d has parent %X, journal has %X",
			ErrConflict, e.Height(), e.Header.LastBlockId.Hash, prev.BlockHash)
	case !bytes.Equal(e.Header.AppHash, prev.Root):
		return fmt.Errorf("%w: block %d was executed on app hash %X, journal has %X",
			ErrConflict, e.Height(), e.Header.AppHash, prev.Root)
	case !slices.EqualFunc(e.Stores, prev.Stores, func(a, b StoreWrites) bool { return a.Store == b.Store }):
		return fmt.Errorf("%w: set of stores changed at height %d", ErrConflict, e.Height())
	}
	return nil
}

// check rejects entries that could not be replayed or read back.
func (e Entry) check() error {
	if e.Height() < 1 || len(e.BlockHash) == 0 || len(e.Root) == 0 {
		return fmt.Errorf("journal: entry at height %d lacks a height, block hash or app hash", e.Height())
	}
	for i, s := range e.Stores {
		if i > 0 && e.Stores[i-1].Store >= s.Store {
			return fmt.Errorf("journal: stores out of order at %q", s.Store)
		}
		for j, w := range s.Writes {
			if len(w.Key) == 0 || j > 0 && bytes.Compare(s.Writes[j-1].Key, w.Key) >= 0 {
				return fmt.Errorf("journal: keys out of order in store %q at %X", s.Store, w.Key)
			}
		}
	}
	return nil
}

func appendBytes(dst, b []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(b))), b...)
}

func (e Entry) encode() ([]byte, error) {
	header, err := e.Header.Marshal()
	if err != nil {
		return nil, err
	}
	out := appendBytes([]byte{entryVersion}, header)
	out = appendBytes(out, e.BlockHash)
	out = appendBytes(out, e.Root)
	out = binary.AppendUvarint(out, uint64(len(e.Stores)))
	for _, s := range e.Stores {
		out = appendBytes(out, []byte(s.Store))
		out = binary.AppendUvarint(out, uint64(len(s.Writes)))
		for _, w := range s.Writes {
			out = appendBytes(out, w.Key)
			out = appendBytes(out, flat.EncodeValue(w.New))
		}
	}
	return out, nil
}

// decoder reads length-prefixed fields and remembers the first failure.
type decoder struct {
	rest []byte
	bad  bool
}

func (d *decoder) uvarint() uint64 {
	n, size := binary.Uvarint(d.rest)
	if size <= 0 {
		d.bad, d.rest = true, nil
		return 0
	}
	d.rest = d.rest[size:]
	return n
}

func (d *decoder) bytes() []byte {
	n := d.uvarint()
	if n > uint64(len(d.rest)) {
		d.bad, d.rest = true, nil
		return nil
	}
	out := bytes.Clone(d.rest[:n])
	d.rest = d.rest[n:]
	return out
}

func decodeEntry(b []byte) (e Entry, err error) {
	if len(b) == 0 || b[0] != entryVersion {
		return Entry{}, fmt.Errorf("%w: unknown journal entry version", flat.ErrCorrupt)
	}
	d := &decoder{rest: b[1:]}
	if err := e.Header.Unmarshal(d.bytes()); err != nil {
		return Entry{}, fmt.Errorf("%w: journal header: %v", flat.ErrCorrupt, err)
	}
	e.BlockHash, e.Root = d.bytes(), d.bytes()
	for n := d.uvarint(); n > 0 && !d.bad; n-- {
		s := StoreWrites{Store: string(d.bytes())}
		for m := d.uvarint(); m > 0 && !d.bad; m-- {
			w := Write{Key: d.bytes()}
			if w.New, err = flat.DecodeValue(d.bytes()); err != nil {
				return Entry{}, err
			}
			s.Writes = append(s.Writes, w)
		}
		e.Stores = append(e.Stores, s)
	}
	if d.bad || len(d.rest) != 0 {
		return Entry{}, fmt.Errorf("%w: journal entry has the wrong length", flat.ErrCorrupt)
	}
	return e, nil
}
