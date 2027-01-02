package router

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/tracekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// errReleased means the old IAVL data of a height is gone or about to go.
var errReleased = fmt.Errorf("%w: IAVL has released the height", flat.ErrPruned)

// newestKey holds the newest height that may be read from IAVL, as a big-endian
// uint64. Without it that is the last IAVL height. It only goes down.
func newestKey() []byte { return flat.MetaKey("iavl/newest") }

func readNewest(db pebble.Reader, last int64) (int64, error) {
	bz, closer, err := db.Get(newestKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return last, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(bz) != 8 || binary.BigEndian.Uint64(bz) > uint64(last) {
		return 0, fmt.Errorf("%w: newest IAVL height %x", flat.ErrCorrupt, bz)
	}
	return int64(binary.BigEndian.Uint64(bz)), nil
}

// Newest returns the newest height that may still be read from IAVL.
func (s *Store) Newest() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newest
}

// FrozenView opens a view of a height on IAVL, also if flat covers it. Compare
// it with flat, or hold it to keep the height.
func (s *Store) FrozenView(height int64) (types.CacheMultiStore, error) {
	store, err := s.frozen(height)
	if err != nil {
		return nil, err
	}
	return store.CacheMultiStoreWithVersion(height)
}

// An older repair copy can predate retirement. Persist the read ceiling in
// IAVL itself before deleting keys, alongside the live router's boundary.
var sourceNewest = []byte("flat/newest")

func RecordSourceRetirement(db dbm.DB, keep int64) error {
	return db.SetSync(sourceNewest, binary.BigEndian.AppendUint64(nil, uint64(keep)))
}

// RecordRetirement records the live router's boundary.
func RecordRetirement(db pebble.Writer, keep int64) error {
	return db.Set(newestKey(), binary.BigEndian.AppendUint64(nil, uint64(keep)), pebble.Sync)
}

// Retire durably ends IAVL reads above keep, also for proofs, and reports
// whether every view above keep has closed. Only then may their data go. Call it
// again until it has. Except for a keep of 0, which ends all IAVL reads, flat
// must have published keep.
func (s *Store) Retire(keep int64) (drained bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if keep < s.newest {
		if err := RecordRetirement(s.db, keep); err != nil {
			return false, err
		}
		s.newest = keep
		s.loaded = nil // it starts from a root that is about to go
	}
	for height := range s.pins {
		if height > keep {
			return false, nil
		}
	}
	return true, nil
}

// ReadersBelow reports whether a view of an IAVL height below cutoff is open.
// The cutoff must already be durable, which stops new ones.
func (s *Store) ReadersBelow(cutoff int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for height := range s.pins {
		if height < cutoff {
			return true
		}
	}
	return false
}

// pin keeps the IAVL data of one height while something can reach the pin. It
// has a pointer because Go may never run the cleanup of a tiny object without.
type pin struct {
	store  *Store
	height int64
}

func (s *Store) pin(height int64) *pin {
	s.pins[height]++
	return &pin{s, height}
}

func (s *Store) unpin(height int64) {
	if s.pins[height]--; s.pins[height] == 0 {
		delete(s.pins, height)
	}
}

func (s *Store) release(height int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unpin(height)
}

// pinnedStore is one store of a frozen view. IAVL loads nodes as it reads, so
// the view and its iterators must hold the pin until their last read.
type pinnedStore struct {
	types.KVStore
	pin *pin
}

func (s pinnedStore) Get(key []byte) []byte {
	defer runtime.KeepAlive(s.pin)
	return s.KVStore.Get(key)
}

func (s pinnedStore) Has(key []byte) bool {
	defer runtime.KeepAlive(s.pin)
	return s.KVStore.Has(key)
}

func (s pinnedStore) Iterator(start, end []byte) types.Iterator {
	return pinnedIterator{s.KVStore.Iterator(start, end), s.pin}
}

func (s pinnedStore) ReverseIterator(start, end []byte) types.Iterator {
	return pinnedIterator{s.KVStore.ReverseIterator(start, end), s.pin}
}

func (s pinnedStore) CacheWrap() types.CacheWrap { return cachekv.NewStore(s) }

func (s pinnedStore) CacheWrapWithTrace(w io.Writer, tc types.TraceContext) types.CacheWrap {
	return cachekv.NewStore(tracekv.NewStore(s, w, tc))
}

type pinnedIterator struct {
	types.Iterator
	pin *pin
}

func (it pinnedIterator) Next() {
	defer runtime.KeepAlive(it.pin)
	it.Iterator.Next()
}
