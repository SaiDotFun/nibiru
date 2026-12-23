package history

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Reader reads all stores at one height from one database snapshot. Later
// commits and pruning do not affect it. It is safe for concurrent use; the
// iterators it returns are not.
type Reader struct {
	snap     *pebble.Snapshot
	height   int64
	coverage Coverage
}

var _ flat.Reader = (*Reader)(nil)

// NewReader pins a snapshot at height. Close the Reader after its iterators.
func NewReader(db *pebble.DB, height int64) (*Reader, error) {
	snap := db.NewSnapshot()
	coverage, err := ReadCoverage(snap)
	switch {
	case err != nil:
	case height > coverage.Tip:
		err = fmt.Errorf(
			"%w: height %d, tip %d", flat.ErrFutureHeight, height, coverage.Tip)
	case height < coverage.Oldest:
		err = fmt.Errorf(
			"%w: height %d, oldest %d", flat.ErrPruned, height, coverage.Oldest)
	}
	if err != nil {
		return nil, errors.Join(err, snap.Close())
	}
	return &Reader{snap: snap, height: height, coverage: coverage}, nil
}

func (r *Reader) Height() int64 { return r.height }

func (r *Reader) Close() error { return r.snap.Close() }

// Get returns the state of key at the end of the Reader's height.
func (r *Reader) Get(store string, key []byte) (flat.Value, error) {
	if r.height < r.coverage.Tip {
		value, found, err := r.firstChangeAfter(store, key)
		if err != nil || found {
			return value, err
		}
	}
	live, closer, err := r.snap.Get(flat.LiveKey(store, key))
	if errors.Is(err, pebble.ErrNotFound) {
		return flat.Value{}, nil
	}
	if err != nil {
		return flat.Value{}, err
	}
	defer closer.Close()
	return flat.Value{Present: true, Bytes: append([]byte{}, live...)}, nil
}

func (r *Reader) firstChangeAfter(
	store string, key []byte,
) (value flat.Value, found bool, err error) {
	after := flat.HistoryKey(store, key, r.height+1)
	it, err := r.snap.NewIter(&pebble.IterOptions{
		LowerBound: after,
		UpperBound: prefixEnd(after[:len(after)-8]),
	})
	if err != nil {
		return flat.Value{}, false, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	if !it.First() {
		return flat.Value{}, false, it.Error()
	}
	value, err = flat.DecodeValue(it.Value())
	return value, err == nil, err
}

// Delta returns the net change made by the block at the Reader's height. It
// needs that block's reverse records, so the oldest readable height has none.
func (r *Reader) Delta() (delta flat.Delta, err error) {
	if r.height <= r.coverage.Oldest {
		return flat.Delta{}, fmt.Errorf(
			"%w: no delta for height %d, oldest %d",
			flat.ErrPruned, r.height, r.coverage.Oldest)
	}
	prefix := binary.BigEndian.AppendUint64(
		[]byte{flat.NSChanged}, uint64(r.height))
	it, err := r.snap.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: binary.BigEndian.AppendUint64(
			[]byte{flat.NSChanged}, uint64(r.height)+1),
	})
	if err != nil {
		return flat.Delta{}, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()

	delta.Height = r.height
	for it.First(); it.Valid(); it.Next() {
		name, rest, err := flat.CutEscaped(it.Key()[len(prefix):])
		if err != nil {
			return flat.Delta{}, err
		}
		store, key := string(name), append([]byte{}, rest...)
		old, err := r.recordAt(store, key)
		if err != nil {
			return flat.Delta{}, err
		}
		current, err := r.Get(store, key)
		if err != nil {
			return flat.Delta{}, err
		}
		if n := len(delta.Stores); n == 0 || delta.Stores[n-1].Store != store {
			delta.Stores = append(delta.Stores, flat.StoreDelta{Store: store})
		}
		last := &delta.Stores[len(delta.Stores)-1]
		last.Changes = append(last.Changes,
			flat.Change{Key: key, Old: old, New: current})
	}
	return delta, it.Error()
}

// recordAt reads the reverse record that the changed-key list promises.
func (r *Reader) recordAt(store string, key []byte) (flat.Value, error) {
	encoded, closer, err := r.snap.Get(flat.HistoryKey(store, key, r.height))
	if errors.Is(err, pebble.ErrNotFound) {
		return flat.Value{}, fmt.Errorf(
			"%w: no reverse record for %q/%x at height %d",
			flat.ErrCorrupt, store, key, r.height)
	}
	if err != nil {
		return flat.Value{}, err
	}
	defer closer.Close()
	return flat.DecodeValue(encoded)
}

// Iterator scans the records of store in [start, end) that were present at the
// end of the Reader's height.
func (r *Reader) Iterator(
	store string, start, end []byte, reverse bool,
) (flat.Iterator, error) {
	livePrefix := flat.LiveKey(store, nil)
	liveEnd := prefixEnd(livePrefix)
	if end != nil {
		liveEnd = flat.LiveKey(store, end)
	}
	live, err := r.snap.NewIter(&pebble.IterOptions{
		LowerBound: flat.LiveKey(store, start),
		UpperBound: liveEnd,
	})
	if err != nil {
		return nil, err
	}
	it := &iterator{live: live, prefixLen: len(livePrefix), reverse: reverse}

	if r.height < r.coverage.Tip {
		prefix := flat.AppendEscaped([]byte{flat.NSHistory}, []byte(store))
		it.past = &pastIterator{
			prefix: prefix, height: r.height, reverse: reverse,
		}
		pastEnd := prefixEnd(prefix)
		if end != nil {
			pastEnd = it.past.keyPrefix(end)
		}
		it.past.it, err = r.snap.NewIter(&pebble.IterOptions{
			LowerBound: it.past.keyPrefix(start),
			UpperBound: pastEnd,
		})
		if err != nil {
			return nil, errors.Join(err, live.Close())
		}
		if reverse {
			it.past.it.Last()
		} else {
			it.past.it.First()
		}
		it.past.settle()
	}
	if reverse {
		live.Last()
	} else {
		live.First()
	}
	it.settle()
	return it, nil
}

// prefixEnd returns the end of the range of keys starting with prefix, which
// must end in the 0x01 of an escape terminator.
func prefixEnd(prefix []byte) []byte {
	end := append([]byte{}, prefix...)
	end[len(end)-1]++
	return end
}

// pastIterator walks the keys that changed after height, with their state at
// height. Keys whose last change is at or below height are skipped.
type pastIterator struct {
	it      *pebble.Iterator
	prefix  []byte // NSHistory | escaped(store)
	height  int64
	reverse bool

	valid bool
	key   []byte
	value flat.Value
	err   error
}

// keyPrefix is the prefix shared by all history records of key.
func (p *pastIterator) keyPrefix(key []byte) []byte {
	return flat.AppendEscaped(p.prefix[:len(p.prefix):len(p.prefix)], key)
}

// settle resolves the key under the database iterator, moving on until one
// changed after height. The iterator must be on the first record of a key when
// walking forward and on the last record when walking in reverse.
func (p *pastIterator) settle() {
	p.valid = false
	for p.it.Valid() {
		key, height, err := p.parse()
		if err != nil {
			p.err = err
			return
		}
		if p.reverse && height <= p.height {
			p.it.SeekLT(p.keyPrefix(key))
			continue
		}
		if p.reverse || height <= p.height {
			seek := binary.BigEndian.AppendUint64(
				p.keyPrefix(key), uint64(p.height)+1)
			// Forward, this can land on the next key's first record.
			if p.it.SeekGE(seek); !p.reverse {
				continue
			}
			if !p.it.Valid() {
				// Only a read error can hide the record we came from.
				break
			}
		}
		p.key = key
		p.value, p.err = flat.DecodeValue(p.it.Value())
		p.valid = p.err == nil
		return
	}
	p.err = p.it.Error()
}

func (p *pastIterator) parse() (key []byte, height int64, err error) {
	key, rest, err := flat.CutEscaped(p.it.Key()[len(p.prefix):])
	if err != nil || len(rest) != 8 {
		return nil, 0, fmt.Errorf("%w: history key %x", flat.ErrCorrupt, p.it.Key())
	}
	return key, int64(binary.BigEndian.Uint64(rest)), nil
}

func (p *pastIterator) next() {
	if p.reverse {
		p.it.SeekLT(p.keyPrefix(p.key))
	} else {
		p.it.SeekGE(prefixEnd(p.keyPrefix(p.key)))
	}
	p.settle()
}
