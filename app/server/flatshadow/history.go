package flatshadow

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	gogotypes "github.com/cosmos/gogoproto/types"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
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
	return db.DB.Get(key)
}

// Only localnet and test binaries install this hook.
var trialHistoryMode func() string

// WithRetainedHistory attaches the scheduled localnet's retained source. A
// restored flat-only node may have no application.db at all.
func WithRetainedHistory(db dbm.DB, dataDir string) (dbm.DB, error) {
	return WithHistoryRate(db, dataDir, 0)
}

// WithHistoryRate sets the shared indexing and cleanup budget. An omitted
// or nonpositive rate preserves the default on existing nodes.
func WithHistoryRate(db dbm.DB, dataDir string, operations int) (dbm.DB, error) {
	if operations <= 0 {
		operations = 500
	}
	if backed, ok := db.(pebbleBacked); ok {
		if _, err := removeReleased(backed.DB(), dataDir); err != nil {
			return nil, err
		}
	}
	if found, err := exists(filepath.Join(dataDir, "application.db")); err != nil || !found {
		return db, err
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
	// The predecessor may also have executed U. The router still
	// checks the U-1 commit against the source recorded in flat.
	// The router validates the height and falls back to flat on error.
	if last, readErr := rootmulti.ReadLatestVersion(old.frozen); first > 1 && (readErr != nil || last == 0 || last == first) {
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
	liveDone chan struct{}
	stopLive context.CancelFunc
	repair   repairGate
	source   *oldDB
	blocked  atomic.Bool
	dir      string
	failed   chan error
	mode     string
	rate     rate.Limit
	// Set at the first commit, when the app's options are final. Until then
	// the cleanup cannot know whether the node makes snapshots.
	snapshots atomic.Pointer[snapshotGate]
	once      sync.Once
	cancel    context.CancelFunc
	done      chan struct{}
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
	app    *baseapp.BaseApp
}

func (s *historyStore) Close() error {
	s.db.worker.stop()
	return s.Store.Close()
}

func (s *historyStore) Commit() types.CommitID {
	id := s.Store.Commit()
	if w := s.db.worker; w.snapshots.Load() == nil {
		w.snapshots.Store(newSnapshotGate(s.app.SnapshotManager()))
	}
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
	err = backfill.Run(ctx, backfill.Config{
		Dest: s.db.raw, Source: source, Workers: 1, Limiter: limiter, VerifyBeforePublish: true,
		BeforeWrite: func(ctx context.Context) error {
			if clean.withdrawn {
				return clean.err
			}
			return waitForHistorySpace(ctx, s.db.worker.dir, s.logger, 30*time.Second)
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
			// The next span waits, so nothing reads the source meanwhile. A
			// failure ends the cleanup, not the indexing.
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
	ctx     context.Context
	logger  log.Logger
	pauseAt int64
}

func (s *historySource) Get(key []byte) ([]byte, error) {
	if s.pauseAt != 0 {
		s.logger.Info("flat history paused", "oldest", s.pauseAt)
		<-s.ctx.Done()
		return nil, s.ctx.Err()
	}
	return s.Source.Get(key)
}

// Keep more room for live commits than the stopped import needs.
const historyReserve = 1 << 30

func waitForHistorySpace(ctx context.Context, dir string, logger log.Logger, retry time.Duration) error {
	s := Shadow{dataDir: dir}
	paused := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.checkFree(historyReserve); err == nil {
			if paused {
				logger.Info("resuming flat history indexing")
			}
			return nil
		} else if !paused {
			logger.Error("pausing flat history indexing to preserve space for blocks", "err", err)
			paused = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}
