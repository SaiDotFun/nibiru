// Package flatshadow builds a flat copy of the application state beside a
// running node and keeps it at the node's height. The node keeps using IAVL.
// A failure stops the copy, never the node.
//
// The source is a Pebble checkpoint, so pruning in the running node cannot
// remove the height being imported, and an interrupted import continues from
// the same files after a restart.
package flatshadow

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/capture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Flag turns the shadow copy on.
const Flag = "flat-shadow"

// Names under the data directory.
const (
	flatName       = "flat"
	checkpointName = "flat-source"
	discardedName  = "flat-discarded"
	journalDir     = "flat-journal.db"
	ownedFile      = "flat-shadow.owned"
)

// App is what the shadow needs from the running application.
type App interface{ GetBaseApp() *baseapp.BaseApp }

// pebbleBacked is a cometbft-db database that exposes its Pebble instance.
type pebbleBacked interface{ DB() *pebble.DB }

// Shadow is a running copy.
type Shadow struct {
	dataDir string
	source  *pebble.DB
	logger  log.Logger
	keys    []types.StoreKey
	pruning func(*multi.Store)
	journal *journal.Journal
	cancel  context.CancelFunc
	check   bool
	done    chan struct{}
	store   atomic.Pointer[multi.Store] // set while following
}

// Start records every block from now on and builds the copy in the background.
// Call it after the application has loaded and before it runs a block. Stop it
// after the last block and before appDB closes. A nil Shadow without an error
// means that this run cannot be recorded, and the log says why. With check, the
// copy is also verified while it follows, which shortens a later switch.
func Start(app any, appDB dbm.DB, dataDir string, check bool, logger log.Logger) (*Shadow, error) {
	a, ok := app.(App)
	if !ok {
		return nil, fmt.Errorf("--%s: %T has no commit store to copy", Flag, app)
	}
	source, ok := appDB.(pebbleBacked)
	if !ok {
		return nil, fmt.Errorf("--%s needs application.db on Pebble; convert it with --db-convert", Flag)
	}
	cms := a.GetBaseApp().CommitMultiStore()
	s := &Shadow{
		dataDir: dataDir, source: source.DB(), check: check, logger: logger.With("module", "flatshadow"),
		pruning: func(store *multi.Store) { store.SetPruning(cms.GetPruning()) },
		done:    make(chan struct{}),
	}
	named, ok := cms.(interface {
		StoreKeysByName() map[string]types.StoreKey
	})
	if !ok {
		return nil, fmt.Errorf("--%s: %T does not list its stores", Flag, cms)
	}
	for _, key := range named.StoreKeysByName() {
		if cms.GetCommitKVStore(key).GetStoreType() == types.StoreTypeIAVL {
			s.keys = append(s.keys, key)
		}
	}
	if err := s.claim(); err != nil {
		return nil, err
	}
	var err error
	if s.journal, err = journal.Open(filepath.Join(dataDir, journalDir), nil); err != nil {
		return nil, err
	}
	if err := s.recover(cms.LastCommitID()); err != nil {
		return nil, errors.Join(err, s.journal.Close())
	}
	if err = capture.Attach(a.GetBaseApp(), s.journal); err != nil {
		// A chain upgrade that changes the stores ends up here once.
		s.logger.Error("not building the flat copy in this run", "error", err.Error())
		return nil, errors.Join(s.discard(), s.journal.Reset(), s.journal.Close())
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go func() {
		defer close(s.done)
		if err := s.run(ctx); err != nil && ctx.Err() == nil {
			s.logger.Error("the flat copy stopped; the node is not affected", "error", err.Error())
		}
	}()
	return s, nil
}

// Height is the last height the copy has committed, or 0 while it is imported.
func (s *Shadow) Height() int64 {
	if store := s.store.Load(); store != nil {
		return store.LastCommitID().Version
	}
	return 0
}

// Stop waits for the current block or import step and closes the copy.
func (s *Shadow) Stop() error {
	s.cancel()
	<-s.done
	return s.journal.Close()
}

func (s *Shadow) path(name string) string { return filepath.Join(s.dataDir, name+".db") }

// recover keeps an earlier copy only if the journal covers every block from it
// to the source's height. Otherwise it starts over.
func (s *Shadow) recover(source types.CommitID) error {
	imported, height, err := s.copied()
	if err != nil {
		return err
	}
	err = s.journal.Recover(source, imported, height)
	if err == nil {
		// Blocks may have run without the shadow before the first entry.
		if _, _, ok := s.journal.Range(); ok || height > 0 && height == source.Version {
			return nil
		}
	} else if !errors.Is(err, journal.ErrGap) && !errors.Is(err, journal.ErrConflict) {
		return err
	} else {
		s.logger.Error("rebuilding the flat copy", "reason", err.Error())
	}
	return errors.Join(s.discard(), s.journal.Reset())
}

// claim marks the flat database as a copy that may be discarded, before it is
// created. Without the mark it can be a node's only state. OpenStore removes
// the mark, and nothing else does.
func (s *Shadow) claim() error {
	owned, err := s.owned()
	if err != nil {
		return err
	}
	if owned {
		// A crash can leave the mark on a node that has just switched.
		if recorded, err := s.recorded(); err != nil {
			return err
		} else if recorded != 0 {
			return fmt.Errorf("--%s: %s is this node's state since height %d", Flag, s.path(flatName), recorded)
		}
		return nil
	}
	if exists, err := exists(s.path(flatName)); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("--%s did not create %s, which may be this node's state; move it away first", Flag, s.path(flatName))
	}
	if err := os.WriteFile(filepath.Join(s.dataDir, ownedFile), nil, 0o600); err != nil {
		return err
	}
	return syncDir(s.dataDir)
}

func (s *Shadow) owned() (bool, error) { return exists(filepath.Join(s.dataDir, ownedFile)) }

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// discard deletes the copy. It renames the copy first, because every start reads
// flat.db and a half-deleted one would stop a node that is on IAVL.
func (s *Shadow) discard() error {
	if err := os.RemoveAll(s.path(discardedName)); err != nil {
		return err
	}
	if err := os.Rename(s.path(flatName), s.path(discardedName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(s.dataDir); err != nil {
		return err
	}
	atStep("discarding")
	return errors.Join(os.RemoveAll(s.path(discardedName)), os.RemoveAll(s.path(checkpointName)))
}

// copied returns the source commit that the copy was imported from and the
// height it has reached. Both are zero without a finished import.
func (s *Shadow) copied() (imported types.CommitID, height int64, err error) {
	if _, err := os.Stat(s.path(flatName)); errors.Is(err, os.ErrNotExist) {
		return imported, 0, nil
	}
	db, _, err := s.openFlat()
	if err != nil {
		return imported, 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	res, err := live.Completed(db)
	if err != nil || res == nil {
		return imported, 0, err
	}
	height, err = latestHeight(db)
	return types.CommitID{Version: res.Height, Hash: res.AppHash}, height, err
}

// latestHeight is 0 if db has no commit.
func latestHeight(db dbm.DB) (int64, error) {
	latest, err := db.Get(history.LatestKey())
	if err != nil || latest == nil {
		return 0, err
	}
	if len(latest) != 8 {
		return 0, fmt.Errorf("%w: latest height", flat.ErrCorrupt)
	}
	return int64(binary.BigEndian.Uint64(latest)), nil
}

func (s *Shadow) openFlat() (dbm.DB, *pebble.DB, error) {
	db, err := dbm.NewDB(flatName, dbm.PebbleDBBackend, s.dataDir)
	if err != nil {
		return nil, nil, err
	}
	return db, db.(pebbleBacked).DB(), nil
}

func (s *Shadow) load(db *pebble.DB) (*multi.Store, error) {
	store := multi.NewStore(db, s.logger)
	for _, key := range s.keys {
		store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	s.pruning(store)
	if err := store.LoadLatestVersion(); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return store, nil
}

func (s *Shadow) run(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	db, raw, err := s.openFlat()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	reportCtx, stopReport := context.WithCancel(ctx)
	defer stopReport()
	go s.report(reportCtx)

	imported, err := s.importLive(ctx, db, raw)
	if err != nil {
		return err
	}
	store, err := s.load(raw)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	s.store.Store(store)
	s.logger.Info("following the node", "from_height", store.LastCommitID().Version)
	if s.check {
		// The check ends before the database closes.
		checkCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		defer func() { stop(); <-done }()
		go func() {
			defer close(done)
			for {
				height, err := flatswitch.Check(checkCtx, raw, s.dataDir, 1)
				if checkCtx.Err() != nil {
					return
				}
				if err != nil {
					s.logger.Error("the check of the flat copy failed", "error", err.Error())
					return
				}
				s.logger.Info("checked the flat copy", "height", height)
				// Later checks read only new blocks, until pruning passes them.
				select {
				case <-checkCtx.Done():
					return
				case <-time.After(10 * time.Minute):
				}
			}
		}()
	}
	return journal.NewReplayer(s.journal, store, s.keys, imported).Follow(ctx)
}

// report logs how far the copy is behind the node, until it has caught up and
// again whenever it falls behind.
func (s *Shadow) report(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for late := false; ; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		base, node, ok := s.journal.Range()
		if !ok {
			continue
		}
		height := s.Height()
		behind := node - max(height, base) // the import starts at or after base
		if late || behind > 1 {
			s.logger.Info("flat copy progress", "node_height", node, "copy_height", height,
				"behind", behind, "journal_bytes", s.journal.Bytes())
		}
		late = behind > 1
	}
}

// importLive copies one height and publishes it as the copy's first commit. It
// returns the source's commit ID at that height, also when done earlier.
func (s *Shadow) importLive(ctx context.Context, db dbm.DB, raw *pebble.DB) (types.CommitID, error) {
	res, err := live.Completed(db)
	if err != nil {
		return types.CommitID{}, err
	}
	if res == nil {
		// Before the first block there is nothing to import. Afterwards the
		// checkpoint's height is at or above the journal's base.
		if err := s.journal.Wait(ctx, 0); err != nil {
			return types.CommitID{}, err
		}
		if err := s.checkpoint(); err != nil {
			return types.CommitID{}, err
		}
		src, err := dbm.NewDB(checkpointName, dbm.PebbleDBBackend, s.dataDir)
		if err != nil {
			return types.CommitID{}, err
		}
		res, err = live.Import(ctx, src, db, live.Options{Progress: func(p live.Progress) {
			s.logger.Debug("importing live state", "phase", p.Phase, "done", p.Done, "total", p.Total)
		}})
		if err := errors.Join(err, src.Close()); err != nil {
			return types.CommitID{}, err
		}
	}
	if latest, err := db.Get(history.LatestKey()); err != nil {
		return types.CommitID{}, err
	} else if latest == nil {
		var info types.CommitInfo
		rawInfo, err := db.Get(flat.MetaKey("import/source"))
		if err != nil {
			return types.CommitID{}, err
		}
		if err := info.Unmarshal(rawInfo); err != nil {
			return types.CommitID{}, err
		}
		if _, err := multi.Adopt(raw, res.Height, info.Timestamp); err != nil {
			return types.CommitID{}, err
		}
		s.logger.Info("imported live state", "height", res.Height, "stores", len(res.Stores))
	}
	return types.CommitID{Version: res.Height, Hash: res.AppHash}, os.RemoveAll(s.path(checkpointName))
}

// checkpoint links the source's current files into their own directory, once.
func (s *Shadow) checkpoint() error {
	dir := s.path(checkpointName)
	if _, err := os.Stat(dir); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := s.source.Checkpoint(tmp, pebble.WithFlushedWAL()); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}
