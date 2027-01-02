package flatshadow

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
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
		// WithOldHeights can attach a reader without an indexing worker.
		if store.worker == nil {
			return workerFor(store.database)
		}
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
const comparisonGrace = 5 * time.Minute
const retryMetadata = "\x00"
const retryFullAudit = "\xff" // Only a full pass clears confirmed source damage.

var retryInterval = 30 * time.Second

// retryStore maps a frozen read, a flat seek and a store check to the
// same store. Metadata and a required full audit have no store.
func retryStore(key string) string {
	if store, ok := strings.CutPrefix(key, retryMetadata); ok {
		return store
	}
	if tail, ok := strings.CutPrefix(key, "s/k:"); ok {
		store, _, _ := strings.Cut(tail, "/")
		return store
	}
	if len(key) > 0 && key[0] == flat.NSLive {
		store, _, err := flat.CutEscaped([]byte(key[1:]))
		if err == nil {
			return string(store)
		}
	}
	return ""
}

// The comparison goroutine is the only writer. Arm the signer before
// touching disk so a blocked write cannot extend the grace period.
func (w *historyWorker) startRetry(db *pebble.DB, now time.Time, key string) error {
	deadline := w.retryUntil.Load()
	if key == retryFullAudit {
		if deadline == nil || now.Before(*deadline) {
			deadline = &now
		}
		w.retryKey = key
		w.retryUntil.Store(deadline)
	} else if deadline == nil {
		until := now.Add(comparisonGrace)
		deadline = &until
		w.retryKey = key
		w.retryUntil.Store(deadline)
	} else if store := retryStore(key); store != "" && store == retryStore(w.retryKey) {
		w.retryKey = key
	}
	raw := binary.BigEndian.AppendUint64(nil, uint64(deadline.UnixNano()))
	b := db.NewBatch()
	defer b.Close()
	if w.retryKey == retryFullAudit {
		if err := b.Delete(prune.AuditCursorKey(), nil); err != nil {
			return err
		}
	}
	if err := b.Set(prune.ComparisonDeadlineKey(), append(raw, w.retryKey...), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

func (w *historyWorker) restoreRetry(db dbm.DB, store *pebble.DB) error {
	raw, err := db.Get(prune.ComparisonDeadlineKey())
	if err != nil || raw == nil {
		return err
	}
	// A completed comparison may outlive the frozen store. In that
	// case no comparison goroutine will ever start to clear a stale limit.
	if pending, err := prune.PendingComparison(store); err != nil {
		return err
	} else if pending == 0 {
		return db.DeleteSync(prune.ComparisonDeadlineKey())
	}
	if len(raw) < 8 {
		return errors.New("invalid flat comparison deadline")
	}
	until := time.Unix(0, int64(binary.BigEndian.Uint64(raw)))
	w.retryKey = string(raw[8:])
	if w.retryKey == retryFullAudit || time.Until(until) > comparisonGrace {
		// A clock change must not buy a fresh grace period.
		until = time.Now()
	}
	w.retryUntil.Store(&until)
	return nil
}

// comparisonSource retries a transient point failure at the same key while
// the audit still has its place. Never keep a snapshot open indefinitely.
// Storage corruption goes straight to the audit's independent confirmation.
type comparisonSource struct {
	live.Source
	ctx   context.Context
	store *historyStore
}

func (w *historyWorker) clearRetry(raw *pebble.DB, key string) error {
	if w.retryUntil.Load() == nil || w.retryKey != key {
		return nil
	}
	if err := raw.Delete(prune.ComparisonDeadlineKey(), pebble.Sync); err != nil {
		return err
	}
	w.retryKey = ""
	w.retryUntil.Store(nil)
	return nil
}

func (r comparisonSource) Get(key []byte) ([]byte, error) {
	w, raw := r.store.db.worker, r.store.db.raw
	for attempt := 0; ; attempt++ {
		value, err := r.Source.Get(key)
		if err == nil {
			if value != nil && w.retryKey != "" {
				if err := w.clearRetry(raw, string(key)); err != nil {
					return nil, err
				}
			}
			return value, nil
		}
		if r.ctx.Err() != nil || live.IsSourceCorruption(err) || errors.Is(err, flat.ErrCorrupt) {
			return nil, err
		}
		if saveErr := w.startRetry(raw, time.Now(), string(key)); saveErr != nil {
			return nil, errors.Join(err, saveErr)
		}
		if attempt > 0 && !time.Now().Before(*w.retryUntil.Load()) {
			return nil, err
		}
		r.store.logger.Error("retrying frozen IAVL read", "attempt", attempt+1, "err", err, "signing_deadline", *w.retryUntil.Load())
		if attempt == 0 {
			continue
		}
		select {
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

// compareImport runs alongside indexing, after the first flat commit. The
// switch record and pending height survive cancellation and process death.
func (s *historyStore) compareImport(ctx context.Context) {
	w := s.db.worker
	// Leave disk capacity for block execution and queries. History indexing
	// has a separate budget, defaulting to 500 operations per second.
	source := live.LimitReads(ctx, s.db.frozen, rate.NewLimiter(comparisonReadsPerSecond, 100))
	source = comparisonSource{source, ctx, s}
	for attempt := 1; ctx.Err() == nil; attempt++ {
		err := s.checkImport(ctx, source)
		if err == nil {
			return
		}
		if rejected(err) {
			w.reject(err)
			if errors.Is(err, live.ErrSourceDamage) {
				s.logger.Error("signing stopped because frozen IAVL is damaged", "err", err, "action", "replace damaged data if local recovery cannot verify the tree")
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		err = errors.Join(err, w.startRetry(s.db.raw, time.Now(), retryMetadata))
		s.logger.Error("retrying the frozen IAVL comparison", "attempt", attempt, "err", err, "signing_deadline", *w.retryUntil.Load())
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryInterval):
		}
	}
}

// retryFlatRead seeks to the same position at the pinned comparison height.
// A successful seek can also reach the end of the store.
func retryFlatRead(raw *pebble.DB, height int64, place string) (err error) {
	store, key, err := flat.CutEscaped([]byte(place[1:]))
	if err != nil {
		return err
	}
	view, err := history.NewReader(raw, height)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	it, err := view.Iterator(string(store), key, nil, false)
	if err != nil {
		return err
	}
	return errors.Join(it.Error(), it.Close())
}

func (s *historyStore) checkImport(ctx context.Context, source live.Source) error {
	raw := s.db.raw
	last, err := prune.PendingComparison(raw)
	if err != nil {
		return err
	}
	if last == 0 {
		w := s.db.worker
		return w.clearRetry(raw, w.retryKey)
	}
	first, err := flatswitch.Recorded(raw)
	if err != nil {
		return err
	}
	if first != last+1 {
		return fmt.Errorf("comparison height %d does not precede switch %d", last, first)
	}
	s.logger.Info("flat comparison started", "height", last, "source_reads_per_second", comparisonReadsPerSecond)
	// Store retries and point reads use disjoint names. A later store
	// must never clear the deadline for an unavailable one.
	w := s.db.worker
	// Probe the persisted read before restarting a walk that may take hours.
	// A missing or corrupt node still needs the normal confirmation and fallback.
	if key := w.retryKey; len(key) > 0 && key[0] == 's' {
		value, readErr := source.Get([]byte(key))
		if readErr != nil && !live.IsSourceCorruption(readErr) && !errors.Is(readErr, flat.ErrCorrupt) {
			return readErr
		}
		if readErr == nil && value != nil {
			if err := w.clearRetry(raw, key); err != nil {
				return err
			}
		}
	}
	if key := w.retryKey; len(key) > 0 && key[0] == flat.NSLive {
		if err := s.probeFlat(ctx, last, key); err != nil {
			return err
		}
	}
	retry := func(store string, status live.AuditStatus) {
		key := retryMetadata + store
		var saveErr error
		switch status {
		case live.Resolved:
			if store != "" && retryStore(w.retryKey) == store {
				key = w.retryKey
			}
			saveErr = w.clearRetry(raw, key)
		case live.SourceDamaged:
			saveErr = w.startRetry(raw, time.Now(), retryFullAudit)
		case live.Suspect:
			saveErr = w.startRetry(raw, time.Now(), key)
		}
		if saveErr != nil {
			s.logger.Error("cannot save comparison retry", "err", saveErr)
		}
	}
	var hash []byte
	var counts map[string]int64
	if w.retryKey == retryFullAudit {
		hash, counts, err = live.AuditWithRetry(ctx, source, raw, last, retry)
	} else {
		hash, counts, err = live.ResumeAudit(ctx, source, raw, last, retry, s.logger)
	}
	// Audit already retries the frozen tree and its alternate path. Keep
	// the replay hold on confirmed source damage until verified recovery.
	if errors.Is(err, live.ErrCopyCorrupt) {
		// The audit has closed its snapshots. A fresh read must encounter
		// the same damage before this node can reject the copy. A clean
		// second audit has checked every record and can finish the comparison.
		if probeErr := s.confirmRead(ctx, last, err); probeErr != nil {
			return probeErr
		}
		firstErr := err
		hash, counts, err = live.AuditWithRetry(ctx, source, raw, last, retry)
		if err != nil && !differs(err) && !errors.Is(err, live.ErrSourceDamage) && !live.SameDamage(firstErr, err) {
			var read *live.FlatReadError
			if errors.As(err, &read) && !errors.Is(err, live.ErrCopyCorrupt) {
				return errors.Join(err, w.startRetry(raw, time.Now(), string(read.Place)))
			}
			return fmt.Errorf("flat read damage at %d was not reproducible: %v", last, err)
		}
	}
	if err != nil {
		var read *live.FlatReadError
		if ctx.Err() == nil && errors.As(err, &read) {
			return errors.Join(err, w.startRetry(raw, time.Now(), string(read.Place)))
		}
		return err
	}
	if err := s.publishComparison(ctx, retryInterval, func() error {
		err := prune.FinishComparison(raw, last, hash, counts)
		// A failed sync may have made the batch visible. Sync the deadline
		// deletion again only if the matching receipt is already present.
		if err != nil {
			if passed, checkErr := prune.ComparisonPassed(raw, last, hash); checkErr == nil && passed {
				return raw.Delete(prune.ComparisonDeadlineKey(), pebble.Sync)
			}
		}
		return err
	}); err != nil {
		return err
	}
	s.logger.Info("compared the flat copy with IAVL", "height", last, "hash", fmt.Sprintf("%X", hash), "records_by_store", counts)
	return nil
}

// confirmRead probes the failing position on a fresh snapshot. Even a
// successful probe must be followed by a complete independent comparison.
func (s *historyStore) confirmRead(ctx context.Context, height int64, damage error) error {
	w, raw := s.db.worker, s.db.raw
	key := retryMetadata
	var read *live.FlatReadError
	if errors.As(damage, &read) {
		key = string(read.Place)
	}
	if err := w.startRetry(raw, time.Now(), key); err != nil {
		s.logger.Error("cannot save comparison retry", "err", err)
	}
	if read == nil {
		return nil
	}
	return s.probeFlat(ctx, height, key)
}

// A recovered seek releases the signer before the long walk starts again.
// After expiry, signing stays paused while the audit confirms corruption.
func (s *historyStore) probeFlat(ctx context.Context, height int64, key string) error {
	w, raw := s.db.worker, s.db.raw
	for attempt := 1; ; attempt++ {
		err := retryFlatRead(raw, height, key)
		if err == nil {
			return w.clearRetry(raw, key)
		}
		remaining := time.Until(*w.retryUntil.Load())
		if remaining <= 0 {
			if pebble.IsCorruptionError(err) || errors.Is(err, flat.ErrCorrupt) {
				return nil
			}
			return err
		}
		s.logger.Error("retrying flat comparison read", "attempt", attempt, "err", err, "signing_deadline", *w.retryUntil.Load())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(remaining, retryInterval)):
		}
	}
}

// The comparison result is still in memory. Retry only the atomic receipt.
func (s *historyStore) publishComparison(ctx context.Context, interval time.Duration, write func() error) error {
	w := s.db.worker
	for attempt := 1; ; attempt++ {
		err := write()
		if err == nil {
			w.retryKey = ""
			w.retryUntil.Store(nil)
			return nil
		}
		saveErr := w.startRetry(s.db.raw, time.Now(), retryMetadata)
		s.logger.Error("retrying comparison receipt", "attempt", attempt, "err", errors.Join(err, saveErr))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// CanRepair requires a durable refusal marker before the process reopens.
func CanRepair(err error) bool { return rejected(err) && !errors.Is(err, errNotMarked) }

func rejected(err error) bool {
	return differs(err) || errors.Is(err, live.ErrCopyCorrupt) || errors.Is(err, live.ErrSourceDamage)
}

// Recheck every live record even on a node that has already retired IAVL.
func (w *historyWorker) startLiveCheck(raw *pebble.DB, logger log.Logger) {
	ctx, cancel := context.WithCancel(context.Background())
	w.stopLive, w.liveDone = cancel, make(chan struct{})
	go func() {
		defer close(w.liveDone)
		retryHistory(ctx, logger, func(ctx context.Context) error {
			err := w.checkLive(ctx, raw)
			if err == nil {
				w.liveReady.Store(true)
			}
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
