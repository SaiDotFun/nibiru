package lthash

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// VerifyLive rescans every live record of a flat database and compares each
// store with its stored summary. It returns flat.ErrCorrupt for a store that
// differs, for records in a store without a summary, and when there are no
// summaries. It does not need a committed height, so it can check an import
// before the import is adopted. Pass a snapshot if db can change meanwhile.
func VerifyLive(db pebble.Reader) error {
	_, err := CheckLive(context.Background(), db, runtime.GOMAXPROCS(0))
	return err
}

// CheckLive is VerifyLive for use beside other work: it stops when ctx ends,
// hashes on at most workers goroutines, and returns the verified summaries.
func CheckLive(ctx context.Context, db pebble.Reader, workers int) (map[string]Summary, error) {
	want, err := storedSummaries(db)
	if err != nil {
		return nil, err
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("%w: the database has no store summaries", flat.ErrCorrupt)
	}
	all, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSLive}, UpperBound: []byte{flat.NSLive + 1},
	})
	if err != nil {
		return nil, err
	}
	// Visit the stores that have records, one seek each.
	scanned := map[string]bool{}
	for all.First(); all.Valid(); {
		store, _, err := flat.CutEscaped(all.Key()[1:])
		if err != nil {
			return nil, errors.Join(fmt.Errorf("live key %x: %w", all.Key(), err), all.Close())
		}
		if err := verifyStore(ctx, db, string(store), want, workers); err != nil {
			return nil, errors.Join(err, all.Close())
		}
		scanned[string(store)] = true
		all.SeekGE(liveEnd(string(store)))
	}
	if err := errors.Join(all.Error(), all.Close()); err != nil {
		return nil, err
	}
	// The rest have no records.
	for store, stored := range want {
		if !scanned[store] && stored != (Summary{}) {
			return nil, mismatch(store, Summary{}, stored)
		}
	}
	return want, nil
}

func verifyStore(
	ctx context.Context, db pebble.Reader, store string, want map[string]Summary, workers int,
) error {
	stored, ok := want[store]
	if !ok {
		return fmt.Errorf("%w: store %q has records but no summary", flat.ErrCorrupt, store)
	}
	prefix := flat.LiveKey(store, nil)
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: liveEnd(store)})
	if err != nil {
		return err
	}
	it.First()
	got, err := scan(ctx, liveIterator{it, len(prefix)}, store, max(1, workers))
	if err != nil {
		return fmt.Errorf("store %q: %w", store, err)
	}
	if got != stored {
		return mismatch(store, got, stored)
	}
	return nil
}

func storedSummaries(db pebble.Reader) (map[string]Summary, error) {
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSSummary}, UpperBound: []byte{flat.NSSummary + 1},
	})
	if err != nil {
		return nil, err
	}
	out := map[string]Summary{}
	for it.First(); it.Valid(); it.Next() {
		store := string(it.Key()[1:])
		if out[store], err = Decode(it.Value()); err != nil {
			return nil, errors.Join(fmt.Errorf("store %q: %w", store, err), it.Close())
		}
	}
	return out, errors.Join(it.Error(), it.Close())
}

// liveEnd is the end of a store's live records.
func liveEnd(store string) []byte {
	end := flat.LiveKey(store, nil)
	end[len(end)-1]++ // the escaped name ends in 0x01
	return end
}

// liveIterator is a flat.Iterator over one store's live records.
type liveIterator struct {
	*pebble.Iterator
	prefixLen int
}

func (it liveIterator) Key() []byte { return it.Iterator.Key()[it.prefixLen:] }
func (it liveIterator) Next()       { it.Iterator.Next() }
