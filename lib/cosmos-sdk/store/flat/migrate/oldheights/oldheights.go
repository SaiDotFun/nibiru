// Package oldheights says whether a node that has switched to the flat store
// still needs its old application.db. It only reads.
//
// The flat store answers every height from its import on, and the switch and a
// rollback to the last IAVL height need nothing else. The old database is left
// with the heights before the import, for as long as the pruning settings keep
// them, and with the IAVL proofs of the heights that both have.
package oldheights

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// ErrEmpty means the old database has no commits. A node on the flat store
// creates an empty one when it starts without the old files.
var ErrEmpty = errors.New("application.db is empty: it was already removed")

// Range is an inclusive range of heights. IAVL may lack some between its ends.
// The zero value is empty.
type Range struct{ First, Last int64 }

// Empty reports whether r has no heights.
func (r Range) Empty() bool { return r == Range{} }

// Report says what the old database is still good for.
type Report struct {
	Tip        int64 // last height of the flat store
	LastIAVL   int64 // last height of the old database
	OldestFlat int64 // oldest height that the flat store answers

	// Needed are the heights that the pruning settings keep and only the old
	// database has.
	Needed Range
	// ProofsOnly are the heights that the settings keep and both have. The flat
	// store has no IAVL proofs for them.
	ProofsOnly Range
	// OnlyOld are all heights that the old database has and the flat store does
	// not, whether or not the settings still keep them. An export or a query can
	// read them until the old database is removed.
	OnlyOld Range
	// FreeAt is the tip at which the settings keep no height of the old
	// database, or 0 if they always do.
	FreeAt int64
}

// Free reports whether removing the old database loses nothing that the pruning
// settings keep.
func (r Report) Free() bool { return r.Needed.Empty() && r.ProofsOnly.Empty() }

// Check compares the old database with the flat store in db, which must have
// taken over from it. opts are the node's pruning settings. It costs a few
// lookups per store, whatever the size of the databases.
func Check(db pebble.Reader, old dbm.DB, opts pruningtypes.PruningOptions) (Report, error) {
	last, err := lastCommit(old)
	if err != nil {
		return Report{}, err
	}
	source, err := takenOverFrom(db)
	if err != nil {
		return Report{}, err
	}
	if source.Version != last.Version || !bytes.Equal(source.Hash(), last.Hash()) {
		return Report{}, fmt.Errorf(
			"application.db ends at %d with app hash %X, but the flat store took over at %d from %X",
			last.Version, last.Hash(), source.Version, source.Hash())
	}
	covered, err := history.ReadCoverage(db)
	if err != nil {
		return Report{}, err
	}
	r := Report{Tip: covered.Tip, LastIAVL: last.Version, OldestFlat: covered.Oldest}

	kept := int64(1)
	if opts.Strategy != pruningtypes.PruningNothing {
		if opts.KeepRecent < uint64(covered.Tip) {
			kept = covered.Tip - int64(opts.KeepRecent)
		}
		if opts.KeepRecent < uint64(math.MaxInt64-last.Version) {
			r.FreeAt = last.Version + int64(opts.KeepRecent) + 1
		}
	}
	if r.Needed, err = heights(old, last, kept, min(covered.Oldest-1, last.Version)); err != nil {
		return Report{}, err
	}
	if r.ProofsOnly, err = heights(old, last, max(kept, covered.Oldest), last.Version); err != nil {
		return Report{}, err
	}
	r.OnlyOld, err = heights(old, last, 1, min(covered.Oldest-1, last.Version))
	return r, err
}

func lastCommit(old dbm.DB) (*types.CommitInfo, error) {
	height := rootmulti.GetLatestVersion(old)
	if height == 0 {
		return nil, ErrEmpty
	}
	info, err := rootmulti.NewStore(old, log.NewNopLogger()).GetCommitInfo(height)
	if err != nil {
		return nil, fmt.Errorf("application.db: height %d: %w", height, err)
	}
	return info, nil
}

func takenOverFrom(db pebble.Reader) (*types.CommitInfo, error) {
	raw, closer, err := db.Get(multi.SourceKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, errors.New("the flat store did not take over from an application.db")
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var info types.CommitInfo
	if err := info.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("%w: import source: %w", flat.ErrCorrupt, err)
	}
	return &info, nil
}

// heights returns the first and last height from first to last that any IAVL
// store still has a tree for.
func heights(old dbm.DB, info *types.CommitInfo, first, last int64) (Range, error) {
	var out Range
	if first > last {
		return out, nil
	}
	for _, store := range info.StoreInfos {
		root := func(height int64) []byte { // IAVL v0.20 keeps a tree's root here
			return binary.BigEndian.AppendUint64([]byte("s/k:"+store.Name+"/r"), uint64(height))
		}
		low, err := firstHeight(old.Iterator(root(first), root(last+1)))
		if err != nil {
			return Range{}, fmt.Errorf("application.db: store %s: %w", store.Name, err)
		}
		if low == 0 {
			continue
		}
		high, err := firstHeight(old.ReverseIterator(root(first), root(last+1)))
		if err != nil {
			return Range{}, fmt.Errorf("application.db: store %s: %w", store.Name, err)
		}
		if out.First == 0 || low < out.First {
			out.First = low
		}
		out.Last = max(out.Last, high)
	}
	return out, nil
}

func firstHeight(it dbm.Iterator, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	defer it.Close()
	if !it.Valid() {
		return 0, it.Error()
	}
	key := it.Key()
	return int64(binary.BigEndian.Uint64(key[len(key)-8:])), nil
}
