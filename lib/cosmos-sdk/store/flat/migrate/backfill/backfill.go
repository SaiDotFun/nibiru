// Package backfill extends a flat store's history backward from the retained
// versions of an IAVL application.db.
//
// Run compares the committed trees of heights H-1 and H and records the prior
// state of each changed key at height H, and the commit info of H-1. It lowers
// the oldest covered height in the same synced batch as the last records that
// height needs, so a killed run resumes from the last published height. Records
// written ahead of that batch are at or below the oldest covered height, where
// no reader looks, and the next run writes the same bytes again.
package backfill

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/cockroachdb/pebble"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
)

const (
	// spanHeights is how many heights one worker converts per publication.
	spanHeights = 64
	// maxBatchBytes bounds memory when an upgrade rewrites a whole store.
	maxBatchBytes = 4 << 20
)

// ErrSourcePruned means the source no longer has the next older height.
var ErrSourcePruned = errors.New("backfill: height is not retained by the source")

// Config describes one run.
type Config struct {
	// Source is the IAVL application.db. It is only read, and may be pruned
	// while the run is in progress.
	Source Source
	// Dest is the flat database. Its live import must have set OldestKey.
	Dest *pebble.DB
	// Workers is how many spans of heights are converted at once. Each has at
	// most one source read outstanding. Values below 1 mean 1.
	Workers int
	// Limiter, if set, is charged one token per source read and per record
	// written. The caller may change its rate during the run. To pause, cancel
	// the context and call Run again later.
	Limiter *rate.Limiter
	// BeforeSpan reports the oldest source height needed through verification
	// before starting each worker. Earlier workers may still be reading.
	BeforeSpan func(oldest int64)
	// BeforeWrite can wait for disk space without holding a database lock.
	BeforeWrite func(context.Context) error
	// VerifyBeforePublish reads the durable span back before queries can see it.
	VerifyBeforePublish bool
	// OnPublish, if set, is called after each durable extension of coverage.
	OnPublish func(Progress)
}

// Progress counts the work of one run.
type Progress struct {
	Oldest  int64 // oldest height the flat store now covers
	Records int64 // reverse records published
	Lookups int64 // source reads, including those of unpublished heights
}

// OldestKey holds the oldest height backfill has covered, as a big-endian
// uint64. Whatever creates the flat database sets it once, to the height of the
// verified live records. After that only Run writes it, and only lowers it.
func OldestKey() []byte { return flat.MetaKey("backfill/oldest") }

// Oldest returns the oldest height backfill has covered. Pruning may have
// raised the oldest readable height above it, see OldestReadable.
func Oldest(r pebble.Reader) (height int64, found bool, err error) {
	return metaHeight(r, OldestKey())
}

// OldestReadable returns the oldest height that queries can read: the larger
// of the backfilled height and the prune cutoff.
func OldestReadable(r pebble.Reader) (int64, error) {
	oldest, _, err := Oldest(r)
	if err != nil {
		return 0, err
	}
	cutoff, _, err := metaHeight(r, cutoffKey())
	return max(oldest, cutoff), err
}

// cutoffKey is written by the pruner, which only raises it.
func cutoffKey() []byte { return flat.MetaKey("prune/cutoff") }

func metaHeight(r pebble.Reader, key []byte) (height int64, found bool, err error) {
	bz, closer, err := r.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer closer.Close()
	if len(bz) != 8 || binary.BigEndian.Uint64(bz) > math.MaxInt64 {
		return 0, false, fmt.Errorf("%w: %q", flat.ErrCorrupt, key)
	}
	return int64(binary.BigEndian.Uint64(bz)), true, nil
}

type runner struct {
	Config
	iavl *reader
}

// span is the transitions from height from down to height to. The worker sets
// the remaining fields before closing done.
type span struct {
	from, to int64
	done     chan struct{}
	reached  int64 // every transition above this height is recorded
	records  int64
	batch    *pebble.Batch
	err      error
}

// Run converts heights newest first until coverage reaches the prune cutoff,
// which may rise during the run, or height 1. It returns ErrSourcePruned when
// the source ends before that. Everything published before an error remains
// valid. Only one Run may use Dest at a time.
func Run(ctx context.Context, cfg Config) error {
	oldest, found, err := Oldest(cfg.Dest)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("backfill: the live import has not finished")
	}
	iavl, err := newReader(cfg.Source, cfg.Limiter)
	if err != nil {
		return err
	}
	r := &runner{Config: cfg, iavl: iavl}

	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()

	var queue []*span // newest first
	next := oldest
	var records int64
	var failed error
	for {
		cutoff, _, err := metaHeight(cfg.Dest, cutoffKey())
		if err != nil {
			return err
		}
		stop := max(cutoff, 1)
		if oldest <= stop {
			return nil
		}
		if failed != nil {
			return failed
		}
		for len(queue) < max(cfg.Workers, 1) && next > stop {
			s := &span{from: next, to: max(next-spanHeights, stop), done: make(chan struct{})}
			if cfg.BeforeSpan != nil {
				cfg.BeforeSpan(s.to)
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer close(s.done)
				s.err = r.convert(ctx, s)
			}()
			queue = append(queue, s)
			next = s.to
		}
		s := queue[0]
		queue = queue[1:]
		<-s.done
		if s.reached < s.from {
			if cfg.BeforeWrite != nil {
				if err := cfg.BeforeWrite(ctx); err != nil {
					return errors.Join(err, s.batch.Close())
				}
			}
			if cfg.VerifyBeforePublish {
				if err := errors.Join(s.batch.Commit(pebble.Sync), s.batch.Close()); err != nil {
					return err
				}
				snap := cfg.Dest.NewSnapshot()
				err := verifyTransitions(ctx, snap, cfg.Source, cfg.Limiter, s.reached, s.from)
				if err = errors.Join(err, snap.Close()); err != nil {
					return err
				}
				s.batch = cfg.Dest.NewBatch()
			}
			if err := publish(s); err != nil {
				return err
			}
			oldest = s.reached
			records += s.records
			if cfg.OnPublish != nil {
				cfg.OnPublish(Progress{
					Oldest: oldest, Records: records, Lookups: iavl.lookups.Load(),
				})
			}
		}
		// The cutoff may have passed the failed height during the span. Then
		// nothing is left to do.
		failed = s.err
	}
}

func publish(s *span) error {
	oldest := binary.BigEndian.AppendUint64(nil, uint64(s.reached))
	if err := s.batch.Set(OldestKey(), oldest, nil); err != nil {
		return err
	}
	// Syncing this batch also syncs the records written ahead of it.
	return errors.Join(s.batch.Commit(pebble.Sync), s.batch.Close())
}

func (r *runner) convert(ctx context.Context, s *span) error {
	s.reached = s.from
	s.batch = r.Dest.NewBatch()
	newer, err := r.iavl.commit(ctx, s.from)
	if err != nil {
		return err
	}
	for h := s.from; h > s.to; h-- {
		older, err := r.iavl.commit(ctx, h-1)
		if err != nil {
			return err
		}
		// A separate batch keeps a failed height out of the span's batch.
		batch := r.Dest.NewBatch()
		records, err := r.transition(ctx, batch, h, older.roots, newer.roots)
		if err == nil {
			// Copied unchanged, so the block time and the IAVL hashes behind
			// that height's app hash stay available.
			err = batch.Set(history.CommitInfoKey(h-1), older.raw, nil)
		}
		if err != nil {
			return errors.Join(err, batch.Close())
		}
		if err := errors.Join(s.batch.Apply(batch, nil), batch.Close()); err != nil {
			return err
		}
		if err := r.writeAhead(ctx, s.batch); err != nil {
			return err
		}
		s.records += records
		s.reached = h - 1
		newer = older
	}
	return nil
}

// transition records the state before height h of every key that h changed.
func (r *runner) transition(
	ctx context.Context, batch *pebble.Batch, h int64, older, newer map[string]hash,
) (records int64, err error) {
	err = r.iavl.changes(ctx, h, older, newer, func(name string, key []byte, old, _ flat.Value) error {
		if err := r.iavl.wait(ctx); err != nil {
			return err
		}
		records++
		if err := batch.Set(flat.HistoryKey(name, key, h), flat.EncodeValue(old), nil); err != nil {
			return err
		}
		if err := batch.Set(flat.ChangedKey(h, name, key), nil, nil); err != nil {
			return err
		}
		return r.writeAhead(ctx, batch)
	})
	if err != nil {
		return 0, err
	}
	return records, nil
}

// writeAhead empties a full batch into the database without publishing it.
func (r *runner) writeAhead(ctx context.Context, batch *pebble.Batch) error {
	if batch.Len() < maxBatchBytes {
		return nil
	}
	if r.BeforeWrite != nil {
		if err := r.BeforeWrite(ctx); err != nil {
			return err
		}
	}
	if err := batch.Commit(pebble.NoSync); err != nil {
		return err
	}
	batch.Reset()
	return nil
}
