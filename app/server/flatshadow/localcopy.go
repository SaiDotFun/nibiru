package flatshadow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// The next committed header binds the previous state. No scanning or file
// operations run on the block path.
type repairRequest struct {
	accept chan repairView
}

type repairView struct {
	snapshot *pebble.Snapshot
	id       types.CommitID
}

type repairGate struct {
	request  atomic.Pointer[repairRequest]
	verified bool // cleanup goroutine only
	rejected bool // the copy failed a range check, cleanup goroutine only
}

func (s *historyStore) SetCommitHeader(header tmproto.Header) {
	s.Store.SetCommitHeader(header)
	s.db.worker.repair.offer(s.db.raw, header)
}

func (g *repairGate) offer(raw *pebble.DB, header tmproto.Header) {
	if req := g.request.Load(); req != nil {
		view := repairView{
			snapshot: raw.NewSnapshot(),
			id:       types.CommitID{Version: header.Height - 1, Hash: bytes.Clone(header.AppHash)},
		}
		select {
		case req.accept <- view:
		default:
			view.snapshot.Close()
		}
	}
}

// Keep the authenticated height and hash beyond the commit-info cutoff.
// A repair never trusts this receipt instead of the successor block.
var repairAnchor = flat.MetaKey("repair/anchor")

var errRejectedCopy = errors.New("the recovery copy has a wrong history record")

func (c *cleanup) ensureCopy(ctx context.Context) error {
	return c.worker.ensureCopy(ctx, c.raw, c.store.Store, c.logger, c.last)
}

func (w *historyWorker) ensureCopy(ctx context.Context, raw *pebble.DB, store *multi.Store, logger log.Logger, last int64) error {
	g := &w.repair
	if g.verified {
		return nil
	}
	dir := w.dir
	path := filepath.Join(dir, rescueName+".db")
	found, err := exists(path)
	if err != nil {
		return err
	}
	if found {
		if err := requireDir(path); err != nil {
			return err
		}
		err := errRejectedCopy
		if !g.rejected {
			err = checkExistingCopy(ctx, path, raw, store, last)
		}
		if err == nil {
			g.verified = true
			return nil
		} else if ctx.Err() != nil || errors.Is(err, os.ErrPermission) {
			return err
		} else {
			logger.Error("rebuilding local recovery copy", "err", err)
		}
	}
	req := &repairRequest{accept: make(chan repairView)}
	g.request.Store(req)
	defer g.request.CompareAndSwap(req, nil)
	var view repairView
	select {
	case <-ctx.Done():
		return ctx.Err()
	case view = <-req.accept:
		g.request.CompareAndSwap(req, nil)
	}
	defer view.snapshot.Close()
	if view.id.Version <= last || len(view.id.Hash) == 0 {
		return fmt.Errorf("invalid repair base %d", view.id.Version)
	}
	copy, err := repairScratch(dir, "flat-save")
	if err != nil {
		return err
	}
	defer os.RemoveAll(copy)
	var id types.CommitID
	err = copyRepairState(ctx, view.snapshot, copy, raw.Metrics().DiskSpaceUsage(), rate.NewLimiter(8<<20, 128<<10))
	if err == nil {
		id, err = checkRepairState(ctx, copy)
	}
	if err == nil && (id.Version != view.id.Version || !bytes.Equal(id.Hash, view.id.Hash)) {
		err = fmt.Errorf("%w: repair copy disagrees with header at %d", flat.ErrCorrupt, view.id.Version+1)
	}
	if err != nil {
		// The new copy may have inherited damage from the live store.
		// Confirm on fresh views before deciding whether to stop signing.
		if errors.Is(err, flat.ErrCorrupt) || pebble.IsCorruptionError(err) {
			return errors.Join(err, w.checkLive(ctx, raw))
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	anchor, err := id.Marshal()
	if err != nil {
		return err
	}
	if err := raw.Set(repairAnchor, anchor, pebble.Sync); err != nil {
		return err
	}
	if found {
		// Keep one rejected copy. After a stop between the renames the next
		// run makes the missing copy again, also once IAVL heights are gone.
		saved, err := repairScratch(dir, "flat-recovery-rejected-last")
		if err != nil {
			return err
		}
		if err := os.Rename(path, saved); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(saved)); err != nil {
			return err
		}
	}
	if err := os.Rename(copy, path); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	g.verified, g.rejected = true, false
	logger.Info("verified local recovery copy", "height", id.Version)
	return nil
}

func checkExistingCopy(ctx context.Context, path string, db *pebble.DB, store *multi.Store, last int64) error {
	id, err := checkRepairState(ctx, path)
	if err != nil {
		return err
	}
	if id.Version <= last {
		return fmt.Errorf("repair height %d must follow %d", id.Version, last)
	}
	anchor, err := id.Marshal()
	if err != nil {
		return err
	}
	raw, closer, err := db.Get(repairAnchor)
	if errors.Is(err, pebble.ErrNotFound) {
		// An installed recovery copy predates its own receipt.
		info, err := store.GetCommitInfo(id.Version)
		if err != nil || info == nil || !bytes.Equal(info.Hash(), id.Hash) {
			return errors.Join(errors.New("repair copy does not match retained commit"), err)
		}
		if err := db.Set(repairAnchor, anchor, pebble.Sync); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		defer closer.Close()
		if !bytes.Equal(raw, anchor) {
			return errors.New("repair copy differs from its verified height or hash")
		}
	}
	return nil
}

// The first copy may predate a publication. Extend it only where needed
// and verify it against the still-pinned roots before releasing them. The
// caller has checked the same range of the live store, so a difference here is
// the copy's own, and the next ensureCopy replaces it.
func (c *cleanup) protectRange(ctx context.Context, keep, newest int64) (err error) {
	path := filepath.Join(c.source.dataDir, rescueName+".db")
	if err := requireDir(path); err != nil {
		return err
	}
	db, err := pebble.Open(path, &pebble.Options{ErrorIfNotExists: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	oldest, ok, err := backfill.Oldest(db)
	if err != nil || !ok {
		return errors.Join(errors.New("missing backup coverage"), err)
	}
	if oldest > keep {
		work, cancel := context.WithCancel(ctx)
		defer cancel()
		err := backfill.Run(work, backfill.Config{
			Source: c.source, Dest: db, Limiter: c.releaser.Limiter,
			BeforeWrite: func(context.Context) error {
				return (&Shadow{dataDir: c.source.dataDir}).checkFree(historyReserve)
			},
			OnPublish: func(p backfill.Progress) {
				if p.Oldest <= keep {
					cancel()
				}
			},
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	if err := backfill.VerifyRange(ctx, db, c.source, c.releaser.Limiter, keep, newest); err != nil {
		if errors.Is(err, backfill.ErrMismatch) {
			c.worker.repair.verified, c.worker.repair.rejected = false, true
		}
		return err
	}
	// The copy must never ask IAVL for a root the live worker can delete.
	return router.RecordRetirement(db, keep)
}

// A joined node owns no IAVL ranges. Its first local block and the
// following header give it a replayable, authenticated recovery point.
type joinedStore struct {
	*multi.Store
	db     activeStore
	logger log.Logger
}

func (s *joinedStore) SetCommitHeader(header tmproto.Header) {
	s.Store.SetCommitHeader(header)
	base := s.ReplayBaseHeight()
	if base == 0 || header.Height < base {
		return
	}
	w := s.db.worker
	w.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		w.cancel = cancel
		w.done = make(chan struct{})
		go func() {
			defer close(w.done)
			defer cancel()
			retryHistory(ctx, s.logger, func(ctx context.Context) error {
				return w.ensureCopy(ctx, s.db.DB(), s.Store, s.logger, base-1)
			}, time.Second)
		}()
	})
	if header.Height > base {
		w.repair.offer(s.db.DB(), header)
	}
}

func (s *joinedStore) Close() error {
	s.db.worker.stop()
	return s.Store.Close()
}
