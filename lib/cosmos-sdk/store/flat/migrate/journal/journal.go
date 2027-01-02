package journal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var (
	// ErrGap means committed blocks are missing from the journal.
	ErrGap = errors.New("journal: missing committed heights")
	// ErrConflict means the journal and a store disagree about the chain or
	// about the set of stores.
	ErrConflict = errors.New("journal: conflicting history")
	// ErrFull means replay fell too far behind and recording stopped.
	ErrFull = errors.New("journal: size limit reached")
)

// defaultMaxBytes bounds the unreplayed entries, so a stalled copy cannot fill
// the disk of a running node.
const defaultMaxBytes = 32 << 30

// Physical keys: the base record, then entryPrefix | height (uint64 BE).
var baseKey = []byte{0x01}

const entryPrefix byte = 0x02

func entryKey(height int64) []byte {
	return binary.BigEndian.AppendUint64([]byte{entryPrefix}, uint64(height))
}

// Journal holds the entries base+1 through tip without holes. The base is the
// identity of the block before the oldest entry. One goroutine may append
// while another reads and prunes. Recover and Reset need both to be stopped.
type Journal struct {
	db       *pebble.DB
	maxBytes int64

	mu      sync.Mutex
	base    *Entry // nil while the journal is empty and unanchored
	tip     *Entry // identity of the newest entry, or the base
	bytes   int64
	failed  error
	changed chan struct{} // closed on every append and failure
}

// Open opens the journal in dir and checks that its heights are contiguous.
func Open(dir string, opts *pebble.Options) (*Journal, error) {
	opts = opts.EnsureDefaults()
	db, err := pebble.Open(dir, opts)
	if err != nil {
		return nil, err
	}
	j := &Journal{db: db, maxBytes: defaultMaxBytes, changed: make(chan struct{})}
	if err := errors.Join(syncParent(opts.FS, dir), j.load()); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return j, nil
}

// syncParent makes a newly created dir survive a power loss. Pebble syncs only
// the directory's contents.
func syncParent(fs vfs.FS, dir string) error {
	parent, err := fs.OpenDir(fs.PathDir(dir))
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

// Close closes the database. Stop recording and replaying first.
func (j *Journal) Close() error { return j.db.Close() }

func (j *Journal) load() error {
	base, err := j.read(baseKey)
	if errors.Is(err, pebble.ErrNotFound) {
		base = nil
	} else if err != nil {
		return err
	}
	it, err := j.db.NewIter(&pebble.IterOptions{LowerBound: entryKey(0), UpperBound: []byte{entryPrefix + 1}})
	if err != nil {
		return err
	}
	defer it.Close()
	tip, size := base, int64(0)
	for it.First(); it.Valid(); it.Next() {
		e, err := decodeEntry(it.Value())
		if err != nil {
			return err
		}
		if tip == nil || !bytes.Equal(it.Key(), entryKey(e.Height())) {
			return fmt.Errorf("%w: stray journal entry %X", flat.ErrCorrupt, it.Key())
		}
		if err := e.follows(*tip); err != nil {
			return err
		}
		id := e.identity()
		tip = &id
		size += int64(len(it.Value()))
	}
	if err := it.Error(); err != nil {
		return err
	}
	j.base, j.tip, j.bytes = base, tip, size
	return nil
}

func (j *Journal) read(key []byte) (*Entry, error) {
	b, closer, err := j.db.Get(key)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	e, err := decodeEntry(b)
	return &e, err
}

// Range returns the base and tip heights. The journal holds the writes of
// base+1 through tip. ok is false before the first entry.
func (j *Journal) Range() (base, tip int64, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.base == nil {
		return 0, 0, false
	}
	return j.base.Height(), j.tip.Height(), true
}

// Bytes returns the encoded size of the retained entries.
func (j *Journal) Bytes() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.bytes
}

// Append syncs the next block to disk. After one failure every later call
// returns the same error, because the journal can no longer be complete.
func (j *Journal) Append(e Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed != nil {
		return j.failed
	}
	j.failed = j.append(e)
	j.wake()
	return j.failed
}

// Fail reports that recording stopped before a block reached Append. Append
// then refuses further blocks, and Wait returns err after the recorded ones. An
// earlier failure is kept. The failure is not stored: after a restart, Recover
// finds the missing heights.
func (j *Journal) Fail(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed == nil && err != nil {
		j.failed = err
		j.wake()
	}
}

// Err returns why recording stopped, or nil.
func (j *Journal) Err() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.failed
}

func (j *Journal) wake() {
	close(j.changed)
	j.changed = make(chan struct{})
}

func (j *Journal) append(e Entry) error {
	if err := e.check(); err != nil {
		return err
	}
	value, err := e.encode()
	if err != nil {
		return err
	}
	if j.bytes+int64(len(value)) > j.maxBytes {
		return fmt.Errorf("%w: %d bytes wait for replay at height %d", ErrFull, j.bytes, e.Height())
	}
	batch := j.db.NewBatch()
	defer batch.Close()
	base := j.base
	if base == nil {
		parent := e.parent()
		base = &parent
		if err := setBase(batch, parent); err != nil {
			return err
		}
	} else if err := e.follows(*j.tip); err != nil {
		return err
	}
	if err := batch.Set(entryKey(e.Height()), value, nil); err != nil {
		return err
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	id := e.identity()
	j.base, j.tip = base, &id
	j.bytes += int64(len(value))
	return nil
}

func setBase(batch *pebble.Batch, base Entry) error {
	value, err := base.encode()
	if err != nil {
		return err
	}
	return batch.Set(baseKey, value, nil)
}

// Wait returns nil once the tip is above height.
func (j *Journal) Wait(ctx context.Context, height int64) error {
	for {
		j.mu.Lock()
		ready := j.tip != nil && j.tip.Height() > height
		failed, changed := j.failed, j.changed
		j.mu.Unlock()
		if ready {
			return nil
		}
		if failed != nil {
			return failed
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// span returns the base and tip identities.
func (j *Journal) span() (base, tip *Entry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.base, j.tip
}

// At returns the entry at a height from base through tip. The base has no
// writes.
func (j *Journal) At(height int64) (Entry, error) {
	base, tip := j.span()
	if base == nil || height < base.Height() || height > tip.Height() {
		return Entry{}, fmt.Errorf("%w: height %d is not in the journal", ErrGap, height)
	}
	if height == base.Height() {
		return *base, nil
	}
	e, err := j.read(entryKey(height))
	if err != nil {
		return Entry{}, err
	}
	return *e, nil
}

// Recover compares the journal with the source store at startup, before any
// block runs. It drops entries above the source, which a rollback of the
// source leaves behind, and reports a crash between the source commit and the
// journal sync as ErrGap. Close such a gap with Append before recording
// resumes, or Reset and import again.
//
// shadow is the height of the flat store, or 0 while it does not exist. A flat
// store above the source holds abandoned blocks and is an ErrConflict. imported
// is the source's commit that the flat store was imported from. Without entries,
// nothing shows which blocks a flat store followed after its import, so only one
// that is still at an import of the source's last commit is accepted.
func (j *Journal) Recover(source, imported types.CommitID, shadow int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if shadow > source.Version {
		return fmt.Errorf("%w: flat store is at %d, source is at %d", ErrConflict, shadow, source.Version)
	}
	if j.base == nil {
		if shadow > 0 && shadow < source.Version {
			return fmt.Errorf("%w: %d through %d", ErrGap, shadow+1, source.Version)
		}
		if shadow > 0 && (shadow != imported.Version || !bytes.Equal(imported.Hash, source.Hash)) {
			return fmt.Errorf("%w: no journal for the flat store at %d, imported at %d with app hash %X; source has %X",
				ErrConflict, shadow, imported.Version, imported.Hash, source.Hash)
		}
		return nil
	}
	if source.Version < j.base.Height() {
		return fmt.Errorf("%w: source is at %d, journal starts after %d", ErrConflict, source.Version, j.base.Height())
	}
	if source.Version < j.tip.Height() {
		if err := j.db.DeleteRange(entryKey(source.Version+1), entryKey(math.MaxInt64), pebble.Sync); err != nil {
			return err
		}
		if err := j.load(); err != nil {
			return err
		}
	}
	if source.Version > j.tip.Height() {
		return fmt.Errorf("%w: %d through %d", ErrGap, j.tip.Height()+1, source.Version)
	}
	if !bytes.Equal(source.Hash, j.tip.Root) {
		return fmt.Errorf("%w: app hash at %d is %X in the source and %X in the journal",
			ErrConflict, source.Version, source.Hash, j.tip.Root)
	}
	return nil
}

// Prune drops the entries through height, which must be durable in the flat
// store, and makes that block the new base. It does its disk work without the
// lock, so it does not delay Append.
func (j *Journal) Prune(height int64) error {
	base, tip := j.span()
	if base == nil || height > tip.Height() {
		return fmt.Errorf("%w: cannot prune through %d", ErrGap, height)
	}
	if height <= base.Height() {
		return nil
	}
	e, err := j.read(entryKey(height))
	if err != nil {
		return err
	}
	var freed int64
	for h := base.Height() + 1; h <= height; h++ {
		value, closer, err := j.db.Get(entryKey(h))
		if err != nil {
			return err
		}
		freed += int64(len(value))
		if err := closer.Close(); err != nil {
			return err
		}
	}
	newBase := e.identity()
	batch := j.db.NewBatch()
	defer batch.Close()
	if err := setBase(batch, newBase); err != nil {
		return err
	}
	if err := batch.DeleteRange(entryKey(0), entryKey(height+1), nil); err != nil {
		return err
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.base = &newBase
	j.bytes -= freed
	return nil
}

// Reset empties the journal so that a new import can start.
func (j *Journal) Reset() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.db.DeleteRange(baseKey, []byte{entryPrefix + 1}, pebble.Sync); err != nil {
		return err
	}
	j.base, j.tip, j.bytes, j.failed = nil, nil, 0, nil
	return nil
}
