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
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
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

// MarshalText encodes the summary as hex.
func (s Summary) MarshalText() ([]byte, error) { return hex.AppendEncode(nil, s[:]), nil }

// UnmarshalText is the inverse of MarshalText.
func (s *Summary) UnmarshalText(text []byte) error {
	b, err := hex.DecodeString(string(text))
	if err != nil {
		return err
	}
	*s, err = Decode(b)
	return err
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
	_, _ = w.hash.Write(s[:]) // never fails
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
	// Writes never fail, and a read fails only at the end of the 2^64-byte output.
	_, _ = w.hash.Write(b)
	_, _ = w.hash.Write(value)
	_, _ = w.hash.XOF().Read(w.lanes[:])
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
		return orderError(b.store, key, b.last)
	}
	b.started = true
	b.last = append(b.last[:0], key...)
	b.summary.Add(b.store, key, value)
	return nil
}

// Summary returns the summary of the records added so far.
func (b *Builder) Summary() Summary { return b.summary }

// Records are handed to hashing goroutines in batches of about this many, or
// this many bytes of keys and values.
const (
	scanBatchRecords = 256
	scanBatchBytes   = 64 << 10
)

// Scan computes a store's summary from every live record at the reader's
// height, independently of the persisted summary. It reads on the calling
// goroutine and hashes on up to GOMAXPROCS others. It returns flat.ErrCorrupt
// when the keys are not in ascending order.
func Scan(r flat.Reader, store string) (sum Summary, err error) {
	it, err := r.Iterator(store, nil, nil, false)
	if err != nil {
		return Summary{}, err
	}
	return scan(context.Background(), it, store, runtime.GOMAXPROCS(0))
}

// scan reads it to the end, hashing on workers goroutines, and closes it.
func scan(ctx context.Context, it flat.Iterator, store string, workers int) (sum Summary, err error) {
	parts := make([]Summary, workers)
	batches := make(chan []flat.Change)
	var wg sync.WaitGroup
	for i := range parts {
		wg.Go(func() {
			for batch := range batches {
				parts[i].apply(store, batch)
			}
		})
	}
	err = readBatches(ctx, it, store, batches)
	close(batches)
	wg.Wait()
	if err := errors.Join(err, it.Close()); err != nil {
		return Summary{}, err
	}
	for i := range parts {
		sum.Merge(&parts[i])
	}
	return sum, nil
}

// readBatches sends every record as an insertion, copied out of the iterator.
func readBatches(ctx context.Context, it flat.Iterator, store string, batches chan<- []flat.Change) error {
	var last []byte
	for first := true; it.Valid(); {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := make([]flat.Change, 0, scanBatchRecords)
		buf := make([]byte, 0, scanBatchBytes)
		for ; it.Valid() && len(batch) < scanBatchRecords && len(buf) < scanBatchBytes; it.Next() {
			key, value := it.Key(), it.Value()
			if !first && bytes.Compare(key, last) <= 0 {
				return orderError(store, key, last)
			}
			start, mid := len(buf), len(buf)+len(key)
			buf = append(append(buf, key...), value...)
			last, first = buf[start:mid], false
			batch = append(batch, flat.Change{Key: last, New: flat.Value{Present: true, Bytes: buf[mid:]}})
		}
		batches <- batch
	}
	return it.Error()
}

func orderError(store string, key, last []byte) error {
	return fmt.Errorf("%w: store %q: key %x is not after %x", flat.ErrCorrupt, store, key, last)
}

// Verify rescans every store in want at the reader's height and compares the
// result with its summary. It returns flat.ErrCorrupt naming the first store,
// in name order, that differs. A Reader cannot list stores, so the caller must
// pass a summary for each one, including empty stores.
func Verify(r flat.Reader, want map[string]Summary) error {
	for _, store := range slices.Sorted(maps.Keys(want)) {
		got, err := Scan(r, store)
		if err != nil {
			return fmt.Errorf("store %q: %w", store, err)
		}
		if stored := want[store]; got != stored {
			return fmt.Errorf("height %d: %w", r.Height(), mismatch(store, got, stored))
		}
	}
	return nil
}

func mismatch(store string, got, stored Summary) error {
	return fmt.Errorf("%w: store %q: records give checksum %x, the stored summary %x",
		flat.ErrCorrupt, store, got.Checksum(), stored.Checksum())
}
