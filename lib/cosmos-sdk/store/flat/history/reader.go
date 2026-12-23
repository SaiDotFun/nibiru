package history

import (
	"bytes"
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
	if end != nil && bytes.Compare(start, end) > 0 {
		end = start // Pebble does not accept inverted bounds.
	}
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

	valid   bool
	key     []byte
	value   flat.Value
	err     error
	records []byte // physical prefix of the current key's records
	seek    []byte // reused seek key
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
		record := p.it.Key()
		if len(record) < len(p.prefix)+8 {
			p.err = fmt.Errorf("%w: history key %x", flat.ErrCorrupt, record)
			return
		}
		p.records = append(p.records[:0], record[:len(record)-8]...)
		if p.recordHeight() <= p.height {
			if p.reverse {
				p.skipKey()
			} else {
				// This can land on the next key's first record.
				p.seekFirstAfter()
			}
			continue
		}
		value, err := flat.DecodeValue(p.it.Value())
		// The last record is usually the only one above height. If it is not,
		// seek, because a hot key can have a record for every block.
		if p.reverse && p.it.Prev() && p.onKey() && p.recordHeight() > p.height {
			if p.seekFirstAfter() {
				value, err = flat.DecodeValue(p.it.Value())
			}
		}
		if err = errors.Join(err, p.it.Error()); err != nil {
			p.err = err
			return
		}
		key, rest, err := flat.CutEscaped(p.records[len(p.prefix):])
		if err != nil || len(rest) != 0 {
			p.err = fmt.Errorf("%w: history key %x", flat.ErrCorrupt, p.records)
			return
		}
		p.key, p.value, p.valid = key, value, true
		return
	}
	p.err = p.it.Error()
}

// recordHeight is the height in the record under the database iterator.
func (p *pastIterator) recordHeight() int64 {
	record := p.it.Key()
	return int64(binary.BigEndian.Uint64(record[len(record)-8:]))
}

// onKey reports whether the database iterator is on the current key's records.
func (p *pastIterator) onKey() bool {
	return p.it.Valid() && bytes.HasPrefix(p.it.Key(), p.records)
}

func (p *pastIterator) seekFirstAfter() bool {
	p.seek = binary.BigEndian.AppendUint64(
		append(p.seek[:0], p.records...), uint64(p.height)+1)
	return p.it.SeekGE(p.seek)
}

// skipKey moves past the current key's records in the walking direction.
func (p *pastIterator) skipKey() {
	if !p.reverse {
		p.it.SeekGE(prefixEnd(p.records))
		return
	}
	// Stepping is cheaper than SeekLT unless the key has many records.
	for i := 0; i < 8 && p.onKey(); i++ {
		p.it.Prev()
	}
	if p.onKey() {
		p.it.SeekLT(p.records)
	}
}

func (p *pastIterator) next() {
	p.skipKey()
	p.settle()
}
