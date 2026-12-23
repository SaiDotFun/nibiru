// Package lthash commits to a store's live records with LtHash, a hash of a
// set that can be updated from the records that changed.
//
// A record is encoded as
//
//	"nibiru/state/v1" | len(store) | store | len(key) | key | len(value) | value
//
// with each length an unsigned 64-bit big-endian integer. BLAKE3 expands the
// encoding to 2048 bytes, read as 1024 little-endian uint16 lanes. A summary is
// the lane-wise sum, modulo 65536, over every live record. It starts at zero
// and does not depend on the order of updates.
//
// A summary counts occurrences, so it cannot by itself detect a record added
// twice or a removal of a record that was never added. Callers supply the
// committed old values, and Builder rejects repeated keys during a scan.
package lthash

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"

	"lukechampine.com/blake3"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// RecordPrefix separates state records from other uses of BLAKE3. A change to
// the record encoding needs a new prefix.
const RecordPrefix = "nibiru/state/v1"

// Size is the length of a summary in bytes.
const Size = 2048

// minChangesPerWorker keeps small deltas on the calling goroutine.
const minChangesPerWorker = 64

// Summary is the LtHash of one store's live records. The zero value is the
// summary of an empty store. Its bytes are the persisted form.
type Summary [Size]byte

// Decode reads a persisted summary.
func Decode(b []byte) (Summary, error) {
	if len(b) != Size {
		return Summary{}, fmt.Errorf("%w: summary has %d bytes, want %d", flat.ErrCorrupt, len(b), Size)
	}
	return Summary(b), nil
}

// Add includes a live record. A nil value is a present empty value.
func (s *Summary) Add(store string, key, value []byte) {
	w := getWorker()
	defer workers.Put(w)
	w.expand(store, key, value)
	s.add(&w.lanes)
}

// Remove takes out a record that was added with exactly these bytes.
func (s *Summary) Remove(store string, key, value []byte) {
	w := getWorker()
	defer workers.Put(w)
	w.expand(store, key, value)
	s.sub(&w.lanes)
}

// Apply replaces each change's old record with its new one. Large deltas are
// split across up to GOMAXPROCS goroutines. The result is the same either way.
func (s *Summary) Apply(d flat.StoreDelta) {
	n := min(runtime.GOMAXPROCS(0), len(d.Changes)/minChangesPerWorker)
	if n <= 1 {
		s.apply(d.Store, d.Changes)
		return
	}
	parts := make([]Summary, n)
	var wg sync.WaitGroup
	for i := range parts {
		lo, hi := i*len(d.Changes)/n, (i+1)*len(d.Changes)/n
		wg.Go(func() { parts[i].apply(d.Store, d.Changes[lo:hi]) })
	}
	wg.Wait()
	for i := range parts {
		s.add(&parts[i])
	}
}

func (s *Summary) apply(store string, changes []flat.Change) {
	w := getWorker()
	defer workers.Put(w)
	for i := range changes {
		c := &changes[i]
		if c.Old.Present {
			w.expand(store, c.Key, c.Old.Bytes)
			s.sub(&w.lanes)
		}
		if c.New.Present {
			w.expand(store, c.Key, c.New.Bytes)
			s.add(&w.lanes)
		}
	}
}

// Merge adds the records summarized by other, which must not overlap with
// those in s. Callers can scan disjoint key ranges in parallel and merge.
func (s *Summary) Merge(other *Summary) { s.add(other) }

// Checksum is the 32-byte BLAKE3 digest of the summary, used as the store's
// hash in the commit info.
func (s *Summary) Checksum() (sum [32]byte) {
	w := getWorker()
	defer workers.Put(w)
	w.hash.Reset()
	w.hash.Write(s[:])
	w.hash.Sum(sum[:0])
	return sum
}

// The lane arithmetic handles four uint16 lanes per 64-bit word. The top bit of
// each lane is computed separately so that no carry or borrow crosses lanes.
const laneTops = 0x8000_8000_8000_8000

func (s *Summary) add(c *Summary) {
	for i := 0; i < Size; i += 8 {
		x := binary.LittleEndian.Uint64(s[i : i+8])
		y := binary.LittleEndian.Uint64(c[i : i+8])
		sum := (x&^laneTops + y&^laneTops) ^ (x^y)&laneTops
		binary.LittleEndian.PutUint64(s[i:i+8], sum)
	}
}

func (s *Summary) sub(c *Summary) {
	for i := 0; i < Size; i += 8 {
		x := binary.LittleEndian.Uint64(s[i : i+8])
		y := binary.LittleEndian.Uint64(c[i : i+8])
		diff := ((x | laneTops) - y&^laneTops) ^ (x^^y)&laneTops
		binary.LittleEndian.PutUint64(s[i:i+8], diff)
	}
}

// worker holds the buffers for expanding records, reused across calls.
type worker struct {
	hash  *blake3.Hasher
	head  []byte
	lanes Summary
}

var workers = sync.Pool{New: func() any { return &worker{hash: blake3.New(32, nil)} }}

func getWorker() *worker { return workers.Get().(*worker) }

// expand writes the record's contribution to w.lanes.
func (w *worker) expand(store string, key, value []byte) {
	b := append(w.head[:0], RecordPrefix...)
	b = binary.BigEndian.AppendUint64(b, uint64(len(store)))
	b = append(b, store...)
	b = binary.BigEndian.AppendUint64(b, uint64(len(key)))
	b = append(b, key...)
	b = binary.BigEndian.AppendUint64(b, uint64(len(value)))
	w.head = b
	w.hash.Reset()
	w.hash.Write(b)
	w.hash.Write(value)
	w.hash.XOF().Read(w.lanes[:])
}

// Builder computes a summary from a store's records in ascending key order,
// for a restore, an import or a full check.
type Builder struct {
	store   string
	last    []byte
	started bool
	summary Summary
}

// NewBuilder starts an empty summary for store.
func NewBuilder(store string) *Builder { return &Builder{store: store} }

// Add includes the next record. It returns flat.ErrCorrupt, without changing
// the summary, when key is not greater than the previous one.
func (b *Builder) Add(key, value []byte) error {
	if b.started && bytes.Compare(key, b.last) <= 0 {
		return fmt.Errorf("%w: store %q: key %x is not after %x", flat.ErrCorrupt, b.store, key, b.last)
	}
	b.started = true
	b.last = append(b.last[:0], key...)
	b.summary.Add(b.store, key, value)
	return nil
}

// Summary returns the summary of the records added so far.
func (b *Builder) Summary() Summary { return b.summary }

// Scan computes a store's summary from every live record at the reader's
// height, independently of the persisted summary.
func Scan(r flat.Reader, store string) (sum Summary, err error) {
	it, err := r.Iterator(store, nil, nil, false)
	if err != nil {
		return Summary{}, err
	}
	defer func() {
		if closeErr := it.Close(); err == nil && closeErr != nil {
			sum, err = Summary{}, closeErr
		}
	}()
	b := NewBuilder(store)
	for ; it.Valid(); it.Next() {
		if err := b.Add(it.Key(), it.Value()); err != nil {
			return Summary{}, err
		}
	}
	if err := it.Error(); err != nil {
		return Summary{}, err
	}
	return b.Summary(), nil
}
