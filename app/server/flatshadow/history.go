package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	gogotypes "github.com/cosmos/gogoproto/types"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// retainedSource limits rootmulti's latest version to the last IAVL
// height in the canonical history.
type retainedSource struct {
	dbm.DB
	height int64
}

func (db retainedSource) Get(key []byte) ([]byte, error) {
	if string(key) == "s/latest" {
		return gogotypes.StdInt64Marshal(db.height)
	}
	value, err := db.DB.Get(key)
	if !pebble.IsCorruptionError(err) {
		return value, err
	}
	// An unbounded point lookup can touch a damaged s/latest table
	// even for a different key. Retry just the requested key.
	it, err := db.Iterator(key, append(bytes.Clone(key), 0))
	if err != nil {
		return nil, err
	}
	if it.Valid() {
		value = bytes.Clone(it.Value())
	} else {
		value = nil
	}
	return value, errors.Join(it.Error(), it.Close())
}

func (db retainedSource) Has(key []byte) (bool, error) {
	value, err := db.Get(key)
	return value != nil, err
}

// Only localnet and test binaries install this hook.
var trialHistoryMode func() string

// WithRetainedHistory attaches the scheduled localnet's retained source. A
// restored flat-only node may have no application.db at all.
func WithRetainedHistory(db dbm.DB, dataDir string) (dbm.DB, error) {
	return WithHistoryRate(db, dataDir, historyRate)
}

// ErrComparisonSource prevents startup without the tree needed for a pending comparison.
var ErrComparisonSource = errors.New("pending flat comparison requires readable application.db")

const restoreComparisonSource = "restore this node's original application.db and restart. If that is impossible, " + joinAgain

// WithHistoryRate sets the shared indexing and cleanup budget. An omitted
// or nonpositive rate preserves the default on existing nodes.
func WithHistoryRate(db dbm.DB, dataDir string, operations int) (dbm.DB, error) {
	both, err := attachHistory(db, dataDir, operations)
	if w := workerFor(db); w != nil {
		w.historyUnavailable = err != nil
	}
	if _, attached := both.(withFrozen); !attached {
		if backed, ok := db.(pebbleBacked); ok {
			height, readErr := prune.PendingComparison(backed.DB())
			if readErr != nil || height != 0 {
				return nil, errors.Join(fmt.Errorf("%w at height %d: %s", ErrComparisonSource, height, restoreComparisonSource), readErr, err)
			}
		}
	}
	return both, err
}

func attachHistory(db dbm.DB, dataDir string, operations int) (dbm.DB, error) {
	if operations <= 0 {
		operations = historyRate
	}
	if backed, ok := db.(pebbleBacked); ok {
		active, _ := db.(activeStore)
		if _, err := removeReleased(backed.DB(), dataDir); err != nil && active.logger != nil {
			active.logger.Error("cannot finish removing released IAVL directory", "path", filepath.Join(dataDir, releasedName), "err", err)
		}
	}
	if found, err := exists(filepath.Join(dataDir, "application.db")); err != nil {
		return db, err
	} else if !found {
		return db, nil
	}
	both, err := WithOldHeights(db, dataDir)
	if err != nil {
		return nil, err
	}
	old := both.(withFrozen)
	old.optionalHistory = true
	source := &oldDB{dataDir: dataDir, db: old.frozen}
	old.frozen = source
	first, err := flatswitch.Recorded(old.raw)
	if err != nil {
		return nil, errors.Join(err, old.frozen.Close())
	}
	// Keep the replay window on read errors. Only a durable release ends it.
	if first > 1 {
		if released, err := source.Has([]byte(deletesKey)); err != nil || !released {
			source.replayBase.Store(first - 1)
		}
	}
	// The predecessor may have executed U or later blocks. The router still
	// checks the U-1 commit against the source recorded in flat.
	// The router validates the height and falls back to flat on error.
	if last, readErr := rootmulti.ReadLatestVersion(old.frozen); first > 1 && (readErr != nil || last == 0 || last >= first) {
		old.frozen = retainedSource{DB: old.frozen, height: first - 1}
	}
	mode := ""
	if trialHistoryMode != nil {
		mode = trialHistoryMode()
	}
	switch mode {
	case "disabled": // disables indexing only
	case "", "default", "pause", "interrupt":
	default:
		return nil, errors.Join(fmt.Errorf("invalid test history mode %q", mode), old.frozen.Close())
	}
	old.worker = workerFor(db)
	if old.worker == nil {
		old.worker = newHistoryWorker(dataDir)
	}
	old.worker.mode, old.worker.source = mode, source
	old.worker.rate = rate.Limit(operations)
	return old, nil
}

// Both shutdown paths join the same worker, including startup failures before
// the server obtains the application's Close function.
type historyWorker struct {
	historyUnavailable bool // startup fell back before the router could open
	retryUntil         atomic.Pointer[time.Time]
	retryKey           string // comparison goroutine only, empty for errors outside point reads

	liveReady atomic.Bool

	liveDone chan struct{}
	stopLive context.CancelFunc
	source   *oldDB
	blocked  atomic.Bool
	dir      string
	failed   chan error
	mode     string
	rate     rate.Limit
	once     sync.Once
	cancel   context.CancelFunc
	done     chan struct{}
}

func (w *historyWorker) stop() {
	if w == nil {
		return
	}
	w.once.Do(func() {}) // prevent a concurrent first commit from starting it
	if w.cancel != nil {
		w.cancel()
		<-w.done
	}
}

type historyStore struct {
	*router.Store
	db     withFrozen
	logger log.Logger
}

// ReplayBaseHeight limits block pruning while the last IAVL state can repair flat.
func (s *historyStore) ReplayBaseHeight() int64 {
	return s.db.worker.source.replayBase.Load()
}

func (s *historyStore) Close() error {
	s.db.worker.stop()
	return s.Store.Close()
}

func (s *historyStore) Commit() types.CommitID {
	id := s.Store.Commit()
	s.start()
	return id
}

func (s *historyStore) start() {
	w := s.db.worker
	w.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		w.cancel = cancel
		w.done = make(chan struct{})
		go func() {
			defer close(w.done)
			defer cancel()
			var checks sync.WaitGroup
			checks.Go(func() { s.checkHistoryTables(ctx) })
			checks.Go(func() { s.compareImport(ctx) })
			defer checks.Wait()
			if w.mode == "disabled" {
				return
			}
			retryHistory(ctx, s.logger, s.run, time.Second)
		}()
	})
}

// A failed read does not require an operator restart. Each attempt starts
// from the durable coverage boundary. Never restart a completed retirement.
func retryHistory(ctx context.Context, logger log.Logger, run func(context.Context) error, delay time.Duration) {
	for ctx.Err() == nil {
		err := run(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		logger.Error("retrying flat history", "err", err, "delay", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(30*time.Second, delay*2)
	}
}

func (s *historyStore) run(ctx context.Context) error {
	// A failed switch to writable mode can leave even the frozen reader closed.
	// Retry before reading the height or constructing the next cleanup.
	if old := s.db.worker.source; old != nil {
		old.mu.RLock()
		retry := old.retryOpen
		old.mu.RUnlock()
		if retry {
			if err := old.reopenWritable(ctx); err != nil {
				return err
			}
		}
	}
	active, err := s.db.Get(multi.ActiveKey())
	if err != nil {
		return err
	}
	last, err := rootmulti.ReadLatestVersion(s.db.frozen)
	if err != nil {
		return fmt.Errorf("flat history: frozen height: %w", err)
	}
	if len(active) != 8 || binary.BigEndian.Uint64(active) != uint64(last+1) {
		return fmt.Errorf("flat history: expected durable activation at %d", last+1)
	}
	start := time.Now()
	s.logger.Info("flat history started", "last_iavl", last, "operations_per_second", s.db.worker.rate)
	source := &historySource{Source: s.db.frozen, ctx: ctx, logger: s.logger}
	if s.db.worker.mode == "pause" {
		source.pauseAt = last
	}
	limiter := rate.NewLimiter(s.db.worker.rate, 100)
	clean, err := s.newCleanup(last, limiter)
	if err != nil {
		return err
	}
	// A write can run in the middle of a transition. Let Run drain its
	// readers before retryHistory re-enters here and expires any roots.
	if err := clean.waitForHistorySpace(ctx, s.db.worker.dir, 30*time.Second); err != nil {
		return err
	}
	// With one worker, conversion and readback take turns using source.
	// Keep both ends of every transition until readback finishes.
	source.clean = clean
	disk := Shadow{dataDir: s.db.worker.dir}
	err = backfill.Run(ctx, backfill.Config{
		Dest: s.db.raw, Source: source, Workers: 1, Limiter: limiter, VerifyBeforePublish: true,
		BeforeSpan: func(oldest int64) { source.keep = oldest },
		BeforeWrite: func(ctx context.Context) error {
			if clean.withdrawn {
				return clean.err
			}
			return disk.checkFree(historyReserve)
		},
		OnPublish: func(p backfill.Progress) {
			snap := s.db.raw.NewSnapshot()
			defer snap.Close()
			coverage, err := history.ReadCoverage(snap)
			cutoff, cutErr := prune.Cutoff(snap)
			if err = errors.Join(err, cutErr); err != nil {
				s.logger.Error("flat history coverage unavailable", "err", err)
				return
			}
			s.logger.Info("flat history published", "oldest", p.Oldest, "tip", coverage.Tip, "cutoff", max(cutoff, 1), "records", p.Records, "lookups", p.Lookups, "elapsed_ms", time.Since(start).Milliseconds())
			// The next span waits, so nothing reads the source meanwhile. An
			// ordinary release error can retry at the next publication.
			clean.step(ctx, p.Oldest)
			if s.db.worker.mode == "interrupt" {
				source.pauseAt = p.Oldest
			}
		},
	})
	if errors.Is(err, backfill.ErrSourcePruned) {
		s.logger.Info("flat history reached the oldest height that IAVL kept", "err", err)
	} else if err != nil {
		return err
	}
	return clean.finish(ctx)
}

// With one worker the next span starts after OnPublish returns. Pause during
// that span's first lookup so the harness can kill a validator deterministically.
type historySource struct {
	backfill.Source
	ctx       context.Context
	logger    log.Logger
	pauseAt   int64
	clean     *cleanup
	keep      int64
	nextCheck time.Time
}

func (s *historySource) Get(key []byte) ([]byte, error) {
	if s.pauseAt != 0 {
		s.logger.Info("flat history paused", "oldest", s.pauseAt)
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	}
	// A pruning interval can end minutes before the next publication.
	// Check between lookups so reopening IAVL never interrupts a read.
	if time.Now().After(s.nextCheck) {
		if err := s.clean.expire(s.ctx, s.keep); err != nil && s.ctx.Err() == nil {
			s.logger.Error("cannot release expired IAVL heights", "err", err)
		}
		s.nextCheck = time.Now().Add(time.Second)
	}
	return s.Source.Get(key)
}

// Keep the import headroom for blocks while indexing.
const historyRate = 500
const historyReserve = importReserve

func (c *cleanup) waitForHistorySpace(ctx context.Context, dir string, retry time.Duration) error {
	s := Shadow{dataDir: dir}
	paused := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !c.linked {
			oldest, found, err := backfill.Oldest(c.raw)
			if err != nil || !found {
				return errors.Join(err, errors.New("flat history: missing import boundary"))
			}
			// A failed delete must not hold up the next span. As at
			// publication, a failed readback withdraws the range.
			c.step(ctx, oldest)
			if err := ctx.Err(); err != nil {
				return err
			}
			if c.withdrawn {
				return c.err
			}
			cutoff, err := prune.Cutoff(c.raw)
			if err != nil || oldest <= max(cutoff, 1) {
				return err // no more index writes, let finish check for retirement
			}
		}
		if err := s.checkFree(historyReserve); err == nil {
			if paused {
				c.logger.Info("resuming flat history indexing")
			}
			return nil
		} else if !errors.Is(err, errLowDisk) {
			return err
		} else if !paused {
			c.logger.Error("pausing flat history indexing to preserve space for blocks", "err", err)
			paused = true
		} else {
			c.logger.Error("flat history still needs more free space", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}
