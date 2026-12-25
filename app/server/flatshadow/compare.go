package flatshadow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	gogotypes "github.com/cosmos/gogoproto/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/capture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
)

// CompareFlag compares the whole copy with IAVL while the node is stopped for the
// switch, also if the comparison while following was complete.
const CompareFlag = "flat-switch-compare"

// differsFile exists once a comparison has found a wrong copy, and says what is
// wrong. It is not part of the copy, so a new import does not remove it: the
// cause can still be there. It refuses only the switch.
const differsFile = "flat-copy.differs"

var errNotMarked = errors.New("cannot record that the flat copy is wrong")

// follow compares each block that the copy has committed with IAVL, and meanwhile
// the whole state once. Both survive a restart. It returns only when ctx ends or
// the copy differs.
func (s *Shadow) follow(ctx context.Context, raw *pebble.DB, store *multi.Store) error {
	atStep("comparing blocks")
	type result struct {
		height int64
		err    error
	}
	whole, running := make(chan result, 1), false
	ctx, stop := context.WithCancel(ctx)
	defer func() {
		stop()
		if running {
			<-whole
		}
	}()
	check, err := capture.NewBlockCheck(s.appDB, raw, nil)
	if err != nil {
		s.logger.Error("cannot compare the flat copy with IAVL", "error", err.Error())
		return err
	}
	var done int64       // height of a finished comparison of the whole state
	var pause time.Time  // no comparison of the whole state before
	var failed time.Time // last report of a failed check of a block
	for {
		height := store.LastCommitID().Version
		err := check.Advance(ctx, height)
		if gap := err; errors.Is(gap, capture.ErrGap) {
			if err = check.Start(height); err == nil {
				s.logger.Info("comparing the flat copy with IAVL from here", "height", height, "reason", gap.Error())
			}
		}
		if err == nil && done != 0 && done <= height {
			if err = check.Whole(done); err == nil {
				atStep("compared")
			} else if errors.Is(err, capture.ErrGap) {
				err = nil // the blocks started again after it, so compare once more
			}
			done = 0
		}
		missing := ""
		if err == nil {
			err = check.Ready(height)
		}
		if errors.Is(err, capture.ErrGap) { // fixed texts, because each change is logged
			missing = "the whole flat copy has not been compared with IAVL yet"
		} else if err != nil {
			missing = "a block of the flat copy could not be compared with IAVL, see the errors in the log"
		}
		s.progress.setCompared(height, missing)
		if errors.Is(err, capture.ErrGap) {
			err = nil
			if !running && done == 0 && time.Now().After(pause) {
				running = true
				go func() {
					defer s.guard.caught()
					r := result{err: errors.New("panic")}
					defer func() { whole <- r }()
					r.height, r.err = s.compareLive(ctx, raw, store)
				}()
			}
		}
		if differs(err) {
			return errors.Join(err, s.markDiffers(err))
		} else if err != nil && ctx.Err() == nil && time.Since(failed) > remindEvery {
			failed = time.Now()
			s.logger.Error("cannot compare a block of the flat copy with IAVL; trying again", "height", height, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-whole:
			running = false
			if differs(r.err) {
				return r.err // marked already
			} else if r.err != nil && ctx.Err() == nil {
				pause = time.Now().Add(remindEvery)
				s.logger.Error("cannot compare the flat copy with IAVL; trying again later", "error", r.err.Error())
			} else if r.err == nil {
				done = r.height
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// compareStopped shows that the complete copy of a stopped node equals IAVL at
// height, the last one before the switch.
func (s *Shadow) compareStopped(ctx context.Context, source dbm.DB, raw *pebble.DB, imported, height int64) error {
	check, err := capture.NewBlockCheck(source, raw, nil)
	if err != nil {
		return err
	}
	if !s.compareAtSwitch {
		if s.rebuilt && imported == height {
			return nil // the import has just read and checked the same state
		}
		if err = check.Advance(ctx, height); err == nil {
			err = check.Ready(height)
		}
		if differs(err) {
			return errors.Join(err, s.markDiffers(err))
		} else if !errors.Is(err, capture.ErrGap) {
			return err
		}
		s.logger.Info("the comparison while following is not complete, so the whole flat copy is compared before the switch, which can take minutes", "reason", err.Error())
	}
	if err := s.compare(ctx, source, raw, height, runtime.GOMAXPROCS(0)); err != nil {
		return err
	}
	// Recorded only now: after a kill the next start compares everything again.
	if err := check.Start(height); err != nil {
		return err
	}
	return check.Whole(height)
}

// compareLive compares the copy with a view of the running node's application.db
// and returns the height of that view.
func (s *Shadow) compareLive(ctx context.Context, raw *pebble.DB, store *multi.Store) (height int64, err error) {
	dir := s.path(compareName)
	if err := os.RemoveAll(dir); err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	source, release, err := s.openSource(compareName, func(db *pebble.DB) error {
		return db.Checkpoint(dir, pebble.WithFlushedWAL())
	})
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, release()) }()
	latest, err := source.Get([]byte("s/latest"))
	if err != nil {
		return 0, err
	}
	if err := gogotypes.StdInt64Unmarshal(&height, latest); err != nil {
		return 0, fmt.Errorf("source latest height: %w", err)
	}
	for store.LastCommitID().Version < height {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return height, s.compare(ctx, source, raw, height, 1)
}

// compare compares every record at height and marks a copy that differs.
func (s *Shadow) compare(ctx context.Context, source live.Source, raw *pebble.DB, height int64, workers int) error {
	atStep("comparing")
	begin := time.Now()
	s.logger.Info("comparing the whole flat copy with IAVL", "height", height, "workers", workers)
	logged := begin
	records, err := live.Compare(ctx, source, raw, height, live.CompareOptions{
		Workers: workers,
		Progress: func(p live.Progress) {
			if time.Since(logged) >= 10*time.Second {
				logged = time.Now()
				s.logger.Info("comparing the whole flat copy with IAVL", "records", p.Done, "of", p.Total,
					"elapsed", time.Since(begin).Round(time.Second).String())
			}
		},
	})
	if differs(err) {
		return errors.Join(err, s.markDiffers(err))
	} else if err != nil {
		return err
	}
	s.logger.Info("compared the flat copy with IAVL", "height", height, "records", records,
		"elapsed", time.Since(begin).String())
	return nil
}

// differs reports whether err says that the copy is wrong, and not only that the
// comparison failed.
func differs(err error) bool {
	var difference *live.Difference
	return errors.As(err, &difference)
}

func (s *Shadow) markDiffers(reason error) (err error) {
	defer func() {
		if err != nil {
			err = s.keepRefusal(err)
		}
	}()
	file, err := os.OpenFile(filepath.Join(s.dataDir, differsFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, reason)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDir(s.dataDir)
}

// Even an empty refusal marker blocks adoption. Linking the existing ownership
// marker needs no new inode or data block for the diagnostic.
func (s *Shadow) keepRefusal(cause error) error {
	err := os.Link(filepath.Join(s.dataDir, ownedFile), filepath.Join(s.dataDir, differsFile))
	if errors.Is(err, os.ErrNotExist) {
		// After ownership passes, only the used marker remains.
		err = os.Link(filepath.Join(s.dataDir, usedFile), filepath.Join(s.dataDir, differsFile))
	}
	if err == nil || errors.Is(err, os.ErrExist) {
		err = syncDir(s.dataDir)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotMarked, errors.Join(cause, err))
	}
	return fmt.Errorf("could not write the comparison diagnostic: %w", cause)
}

// refuseDiffers refuses the switch after a comparison has found a difference.
func (s *Shadow) refuseDiffers() error {
	path := filepath.Join(s.dataDir, differsFile)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	reason, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return fmt.Errorf("this node cannot switch, because a comparison found a wrong flat copy. To run on with IAVL, "+
		"start it without --%s. To switch, keep a copy of %s for the developers, then remove it and %s, and start the "+
		"node again with the same flags: it makes a fresh copy. The difference: %s",
		SwitchFlag, path, s.path(flatName), reason)
}
