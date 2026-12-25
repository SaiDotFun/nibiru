package flatshadow

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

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
// height in the canonical history. The physical DB stays read-only.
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

// WithRetainedHistory attaches the scheduled localnet's retained source. A
// restored flat-only node may have no application.db at all.
func WithRetainedHistory(db dbm.DB, dataDir string) (dbm.DB, error) {
	if found, err := exists(filepath.Join(dataDir, "application.db")); err != nil || !found {
		return db, err
	}
	both, err := WithOldHeights(db, dataDir)
	if err != nil {
		return nil, err
	}
	old := both.(withFrozen)
	old.optionalHistory = true
	first, err := flatswitch.Recorded(old.raw)
	if err != nil {
		return nil, errors.Join(err, old.frozen.Close())
	}
	// The predecessor may also have executed U. The router still
	// checks the U-1 commit against the source recorded in flat.
	if first > 1 && rootmulti.GetLatestVersion(old.frozen) == first {
		old.frozen = retainedSource{DB: old.frozen, height: first - 1}
	}
	mode := os.Getenv("NIBIRU_BACKFILL_MODE")
	switch mode {
	case "disabled":
		return old, nil
	case "", "default", "pause", "interrupt":
	default:
		return nil, errors.Join(fmt.Errorf("invalid NIBIRU_BACKFILL_MODE %q", mode), old.frozen.Close())
	}
	old.worker = workerFor(db)
	if old.worker == nil {
		old.worker = newHistoryWorker(dataDir)
	}
	old.worker.mode = mode
	return old, nil
}

// Both shutdown paths join the same worker, including startup failures before
// the server obtains the application's Close function.
type historyWorker struct {
	liveDone chan struct{}

	repair     repairGate
	retryUntil atomic.Pointer[time.Time]
	retryKey   string // owned by the comparison goroutine
	blocked    atomic.Bool
	dir        string
	failed     chan error
	mode       string
	once       sync.Once
	cancel     context.CancelFunc
	done       chan struct{}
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
			if err := s.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				s.logger.Error("flat history stopped", "err", err)
			}
		}()
	})
}

func (s *historyStore) run(ctx context.Context) error {
	active, err := s.db.Get(multi.ActiveKey())
	if err != nil {
		return err
	}
	last := rootmulti.GetLatestVersion(s.db.frozen)
	if len(active) != 8 || binary.BigEndian.Uint64(active) != uint64(last+1) {
		return fmt.Errorf("flat history: expected durable activation at %d", last+1)
	}
	start := time.Now()
	s.logger.Info("flat history started", "last_iavl", last)
	source := &historySource{Source: s.db.frozen, ctx: ctx, logger: s.logger}
	if s.db.worker.mode == "pause" {
		source.pauseAt = last
	}
	return backfill.Run(ctx, backfill.Config{
		Dest: s.db.raw, Source: source, Workers: 1, Limiter: rate.NewLimiter(500, 100),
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
			if s.db.worker.mode == "interrupt" {
				source.pauseAt = p.Oldest
			}
		},
	})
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

const historyReserve = 256 << 20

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
