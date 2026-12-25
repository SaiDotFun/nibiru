package flatshadow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
)

func newHistoryWorker(dir string) *historyWorker {
	return &historyWorker{dir: dir, failed: make(chan error, 1)}
}

func workerFor(db dbm.DB) *historyWorker {
	switch store := db.(type) {
	case activeStore:
		return store.worker
	case withFrozen:
		return store.worker
	}
	return nil
}

// ComparisonFailure reports a confirmed difference or storage corruption.
func ComparisonFailure(db dbm.DB) <-chan error {
	if w := workerFor(db); w != nil {
		return w.failed
	}
	return nil
}

// WaitForLiveCheck runs before handshake replay, which can commit new blocks.
// A fresh import has no active flat commit to rescan.
func WaitForLiveCheck(ctx context.Context, db dbm.DB) error {
	w := workerFor(db)
	if w == nil || w.liveDone == nil {
		return nil
	}
	done := w.liveDone
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-w.failed:
			return err
		case <-done:
			if !w.blocked.Load() {
				return nil
			}
			done = nil // rejection is writing the marker before sending the error
		}
	}
}

// Pebble can hold its mutex and retry indefinitely. Never call back into
// the database here. Block signing before recording the first failure.
func (w *historyWorker) reject(err error) {
	if w.blocked.CompareAndSwap(false, true) {
		shadow := Shadow{dataDir: w.dir}
		w.failed <- errors.Join(err, shadow.markDiffers(err))
	}
}

const comparisonReadsPerSecond = 1000

// compareImport runs alongside indexing, after the first flat commit. The
// switch record and pending height survive cancellation and process death.
func (s *historyStore) compareImport(ctx context.Context) {
	w := s.db.worker
	// Leave disk capacity for block execution and queries. History indexing
	// has a separate budget, defaulting to 500 operations per second.
	source := live.LimitReads(ctx, s.db.frozen, rate.NewLimiter(comparisonReadsPerSecond, 100))
	for ctx.Err() == nil {
		err := s.checkImport(ctx, source)
		if err == nil {
			return
		}
		if rejected(err) {
			w.reject(err)
			return
		}
		if ctx.Err() != nil {
			return
		}
		s.logger.Error("retrying the frozen IAVL comparison", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (s *historyStore) checkImport(ctx context.Context, source live.Source) error {
	raw := s.db.raw
	last, err := prune.PendingComparison(raw)
	if err != nil || last == 0 {
		return err
	}
	first, err := flatswitch.Recorded(raw)
	if err != nil {
		return err
	}
	if first != last+1 {
		return fmt.Errorf("comparison height %d does not precede switch %d", last, first)
	}
	s.logger.Info("flat comparison started", "height", last, "source_reads_per_second", comparisonReadsPerSecond)
	hash, counts, err := live.Audit(ctx, source, raw, last)
	if errors.Is(err, live.ErrSourceDamage) {
		// Transient reads are retried. Only a repeatable failure of the
		// frozen tree and its alternate path can end the hold without a pass.
		if saveErr := prune.RecordIncomplete(raw, last, err); saveErr != nil {
			return saveErr
		}
		s.logger.Error("flat comparison incomplete, frozen IAVL is damaged, retaining IAVL and resuming normal pruning", "height", last, "err", err)
		return nil
	}
	if errors.Is(err, live.ErrCopyCorrupt) {
		// The audit has closed its snapshots. A fresh read must encounter
		// the same damage before this node can stop signing.
		_, _, again := live.Audit(ctx, source, raw, last)
		if !live.SameDamage(err, again) {
			return fmt.Errorf("flat read damage at %d was not reproducible: %v", last, err)
		}
	}
	if err != nil {
		return err
	}
	if err := prune.FinishComparison(raw, last, hash, counts); err != nil {
		return err
	}
	s.logger.Info("compared the flat copy with IAVL", "height", last, "hash", fmt.Sprintf("%X", hash), "records_by_store", counts)
	return nil
}

// CanRepair requires a durable refusal marker before the process reopens.
func CanRepair(err error) bool { return rejected(err) && !errors.Is(err, errNotMarked) }

func rejected(err error) bool { return differs(err) || errors.Is(err, live.ErrCopyCorrupt) }

// Recheck every live record even on a node that has already retired IAVL.
func (w *historyWorker) startLiveCheck(raw *pebble.DB, logger log.Logger) {
	ctx, cancel := context.WithCancel(context.Background())
	w.stopLive, w.liveDone = cancel, make(chan struct{})
	go func() {
		defer close(w.liveDone)
		retryHistory(ctx, logger, func(ctx context.Context) error {
			err := w.checkLive(ctx, raw)
			if w.blocked.Load() {
				return nil
			}
			return err
		}, time.Second)
	}()
}

// Check one committed view. Confirm damage on a fresh snapshot before repair.
func (w *historyWorker) checkLive(ctx context.Context, raw *pebble.DB) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		snap := raw.NewSnapshot()
		_, err := verify.Check(ctx, snap, 1)
		err = errors.Join(err, snap.Close())
		if !errors.Is(err, flat.ErrCorrupt) && !pebble.IsCorruptionError(err) {
			return err
		}
		if attempt > 0 {
			err = fmt.Errorf("%w: live record check: %w", live.ErrCopyCorrupt, err)
			w.reject(err)
			return err
		}
	}
}
