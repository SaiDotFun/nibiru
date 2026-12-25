// Package flatshadow builds a flat copy of the application state beside a
// running node and keeps it at the node's height. The node keeps using IAVL.
// A failure stops the copy, never the node.
//
// The source is a Pebble checkpoint or a GoLevelDB snapshot, so pruning in the
// running node cannot remove the height being imported. After a restart, an
// interrupted import continues from the checkpoint. A snapshot ends with the
// process, so that import starts over.
package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb"

	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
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
	compareName    = "flat-compare"
	discardedName  = "flat-discarded"
	damagedName    = "flat-damaged" // the operator renames a damaged store to it
	journalDir     = "flat-journal.db"
	ownedFile      = "flat-shadow.owned"
)

// App is what the shadow needs from the running application.
type App interface{ GetBaseApp() *baseapp.BaseApp }

// pebbleBacked is a cometbft-db database that exposes its Pebble instance.
type pebbleBacked interface{ DB() *pebble.DB }

// levelBacked is the same for GoLevelDB.
type levelBacked interface{ DB() *leveldb.DB }

// Shadow is a running copy.
type Shadow struct {
	dataDir         string
	appDB           dbm.DB // the running node's; pebbleBacked or levelBacked
	logger          log.Logger
	keys            []types.StoreKey
	pruning         func(*multi.Store)
	journal         *journal.Journal
	guard           *guard // nil outside a running copy
	sink            *sink
	closeErr        error // read it after done has closed
	cancel          context.CancelFunc
	switchAt        int64 // 0 without a planned switch
	compareAtSwitch bool
	rebuilt         bool          // this start has imported the stopped application
	progress        progress      // for the status
	told            chan struct{} // closed when no status is written any more
	lastPlan        error         // the last answer about a planned upgrade
	planReadAt      time.Time
	done            chan struct{}
	store           atomic.Pointer[multi.Store] // set while following
	imported        atomic.Int64                // progress reports of the running import
	quit            chan struct{}               // closed by Stop
	stopOnce        sync.Once
}

// Start records every block from now on and builds the copy in the background.
// Call it after the application has loaded and before it runs a block. Stop it
// after the last block and before appDB closes. An error means that the flag
// cannot be used here. If only the copy fails, the log says why and the node goes
// on without one. With switchAt, the height of a planned switch, the copy is also
// verified while it follows, so that the switch itself is short.
func Start(app any, appDB dbm.DB, dataDir string, switchAt int64, logger log.Logger) (*Shadow, error) {
	a, ok := app.(App)
	if !ok {
		return nil, fmt.Errorf("--%s: %T has no commit store to copy", Flag, app)
	}
	switch appDB.(type) {
	case pebbleBacked, levelBacked:
	default:
		return nil, fmt.Errorf("--%s needs application.db on Pebble or GoLevelDB, not %T", Flag, appDB)
	}
	cms := a.GetBaseApp().CommitMultiStore()
	s := &Shadow{
		dataDir: dataDir, appDB: appDB, switchAt: switchAt, logger: logger.With("module", "flatshadow"),
		pruning: func(store *multi.Store) { store.SetPruning(cms.GetPruning()) },
		done:    make(chan struct{}),
		quit:    make(chan struct{}),
		told:    make(chan struct{}),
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

	// From here on a failure costs the copy, not the node.
	s.guard = newGuard()
	if switchAt != 0 {
		s.progress.compared = "the flat copy has not been compared with IAVL yet"
		s.progress.tables = "the flat copy has not been checked against its own hashes yet"
	}
	prepared := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				prepared <- fmt.Errorf("panic: %v", p)
			}
		}()
		prepared <- s.prepare(cms.LastCommitID())
	}()
	var err error
	select {
	case err = <-prepared:
	case <-s.guard.failed:
		err = s.guard.err // prepare may never return
		s.closeErr = err
	}
	if err == nil {
		s.sink = &sink{guard: s.guard, append: s.journal.Append}
		// A chain upgrade that changes the stores fails here once.
		err = capture.Attach(a.GetBaseApp(), s.sink)
		if err != nil {
			s.closeErr = s.closeJournal()
			err = errors.Join(err, s.closeErr, s.free())
		}
	} else if outOfSpace(err) {
		err = errors.Join(err, s.free())
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	if err != nil {
		s.guard.fail(err)
		s.logger.Error("no flat copy in this run; the node is not affected", "error", err.Error())
		close(s.done)
		go s.remind()
	} else {
		go s.supervise(ctx)
	}
	if switchAt != 0 {
		go s.tellStatus()
	} else {
		close(s.told)
	}
	return s, nil
}

// closeJournal does not wait for a journal that hangs.
func (s *Shadow) closeJournal() error {
	closed := make(chan error, 1)
	go func() { closed <- s.journal.Close() }()
	select {
	case err := <-closed:
		return err
	case <-s.guard.failed:
		return s.guard.err
	case <-time.After(stopLimit):
		return errors.New("the journal did not close")
	}
}

// prepare opens the journal and decides whether an earlier copy can go on.
func (s *Shadow) prepare(last types.CommitID) (err error) {
	if err := os.RemoveAll(s.path(compareName)); err != nil { // after a kill
		return err
	}
	if s.journal, err = journal.Open(filepath.Join(s.dataDir, journalDir), s.guard.options()); err != nil {
		return err
	}
	if err = s.recover(last); err == nil {
		need := uint64(freeToKeep)
		if _, height, copiedErr := s.copied(); copiedErr != nil {
			err = copiedErr
		} else if height == 0 {
			need = freeToImport
		}
		err = errors.Join(err, s.checkFree(need))
	}
	if err != nil {
		return errors.Join(err, s.journal.Close())
	}
	return nil
}

// supervise runs the copy, and cleans up after it unless a database hangs.
func (s *Shadow) supervise(ctx context.Context) {
	defer close(s.done)
	ran := make(chan error, 1)
	go func() { ran <- s.run(ctx) }()
	var err error
	finished := false
	select {
	case err = <-ran:
		finished = true
	case <-s.guard.failed:
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		err = errStopped
		// The node has committed the queued blocks, so the next start needs them.
		if s.guard.Err() == nil && !s.sink.idle(time.After(stopLimit)) {
			blocks, height := s.sink.behind()
			s.logger.Error("the node stops before the journal of the flat copy has every block; "+
				"the next start imports the state again", "missing", blocks, "node_height", height)
		}
	}
	if err != nil {
		s.guard.fail(err) // no block reaches the journal from now on
	}
	err = s.guard.err
	if !errors.Is(err, errStopped) {
		s.logger.Error("the flat copy stopped; the node is not affected", "error", err.Error())
		go s.remind()
	}
	s.cancel()
	// Stop bounds its own wait. Keep closing a slow copy even after the
	// caller times out. A failed database can hold its locks permanently.
	var abandon <-chan time.Time
	if !errors.Is(err, errStopped) {
		abandon = time.After(stopLimit)
	}
	if !finished {
		select {
		case <-ran:
			finished = true
		case <-abandon:
		}
	}
	if finished && s.sink.idle(abandon) {
		s.closeErr = s.journal.Close()
	} else {
		s.closeErr = errors.New("the flat copy did not stop after a database failure")
	}
	// Without its mark a wrong copy could be used at the next start.
	if outOfSpace(err) || errors.Is(err, errNotMarked) {
		if err := s.free(); err != nil {
			s.logger.Error("failed to delete the flat copy", "error", err.Error())
		}
	}
}

// remind repeats the error, so that an operator can restart the node, and with
// it the import, long before the switch.
func (s *Shadow) remind() {
	tick := time.NewTicker(remindEvery)
	defer tick.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-tick.C:
			s.logger.Error("there is still no usable flat copy; restart the node to import it again", "error", s.guard.err.Error())
		}
	}
}

// Note says, for the operator, what the next start has to do for the switch.
// It runs inside the node's commit, so it must not wait for the copy.
func (s *Shadow) Note() string {
	const imports = ": the next start imports the stopped application first, which takes longer and needs 10 GiB of free disk space"
	s.progress.mu.Lock()
	compared := s.progress.compared
	s.progress.mu.Unlock()
	if err := s.refuseDiffers(); err != nil {
		return "the next start will refuse the switch: " + err.Error()
	}
	switch {
	case s.guard.Err() != nil:
		return "there is no usable flat copy" + imports
	case s.queued() > 0:
		return fmt.Sprintf("%d blocks still wait for the journal of the flat copy: if the disk does not take them within %s",
			s.queued(), stopLimit) + imports
	case s.store.Load() == nil: // not Height, which can wait for the copy's commit
		return "the flat copy is still being imported" + imports
	case compared != "":
		return compared + ": the next start finishes the comparison first, while the node is down, which can take minutes"
	default:
		return ""
	}
}

func (s *Shadow) queued() int {
	blocks, _ := s.sink.behind()
	return blocks
}

// Height is the last height the copy has committed, or 0 while it is imported.
func (s *Shadow) Height() int64 {
	if store := s.store.Load(); store != nil {
		return store.LastCommitID().Version
	}
	return 0
}

// Stop waits for the copy to close. After a timeout, call Stop again before
// reusing the databases in this process.
func (s *Shadow) Stop() error {
	s.stopOnce.Do(func() { close(s.quit) })
	s.cancel()
	select {
	case <-s.done:
		select {
		case <-s.told:
			return s.closeErr
		case <-time.After(time.Second): // it can wait for a journal that hangs
			return errors.Join(s.closeErr, errors.New("the flat copy status writer did not stop"))
		}
	case <-time.After(4 * stopLimit):
		return errors.New("the flat copy did not stop")
	}
}

func (s *Shadow) path(name string) string { return filepath.Join(s.dataDir, name+".db") }

// recover keeps an earlier copy only if the journal covers every block from it
// to the source's height. Otherwise it starts over.
func (s *Shadow) recover(source types.CommitID) error {
	imported, height, err := s.copied()
	if err != nil {
		return err
	}
	if height == 0 {
		// Recover can truncate a rolled-back journal. Never resume a checkpoint
		// from the abandoned branch, even if its height will be replayed.
		entry, e := s.journal.At(imported.Version)
		if e != nil && !errors.Is(e, journal.ErrGap) {
			return e
		}
		if imported.Version == 0 || imported.Version > source.Version || e != nil || !bytes.Equal(entry.Root, imported.Hash) {
			return errors.Join(s.discard(), s.journal.Reset())
		}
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
	// claim has seen that no switch is recorded, and none can be while the
	// application runs. Look at the marks again, because this cannot be undone.
	if owned, err := s.owned(); err != nil {
		return err
	} else if used, err := exists(filepath.Join(s.dataDir, usedFile)); err != nil {
		return err
	} else if recovering, err := s.recovering(); err != nil {
		return err
	} else if !owned || used && !recovering {
		return fmt.Errorf("%s is not a copy that may be deleted", s.path(flatName))
	}
	return s.removeOwnedCopy()
}

// removeOwnedCopy requires the caller to verify that the database is an
// owned copy and has never taken over as the node's live store.
func (s *Shadow) removeOwnedCopy() error {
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
// height it has reached. The height stays zero until adoption.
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
	if err != nil {
		return imported, 0, err
	}
	if res == nil {
		if ok, err := exists(s.path(checkpointName)); err != nil || !ok {
			return imported, 0, err
		}
		raw, err := db.Get(multi.SourceKey())
		if err != nil || raw == nil {
			return imported, 0, err
		}
		var info types.CommitInfo
		if err := info.Unmarshal(raw); err != nil {
			return imported, 0, err
		}
		return types.CommitID{Version: info.Version, Hash: info.Hash()}, 0, nil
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
	db, err := s.open(flatName)
	if err != nil {
		return nil, nil, err
	}
	return db, db.(pebbleBacked).DB(), nil
}

// open opens a database of the copy. Without a guard, as in a node's own store,
// a failed write ends the process.
func (s *Shadow) open(name string) (dbm.DB, error) {
	if s.guard == nil {
		return cmtcfg.OpenDBWithLogger(name, dbm.PebbleDBBackend, s.dataDir, s.logger)
	}
	return openPebble(name, s.dataDir, s.guard.options())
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
	defer s.guard.caught() // before Close, which can hang after a panic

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
	if s.switchAt != 0 {
		// The comparison ends before the database closes.
		compareCtx, stopCompare := context.WithCancel(ctx)
		compared := make(chan struct{})
		defer func() { stopCompare(); <-compared }()
		go func() {
			defer close(compared)
			defer s.guard.caught()
			if err := s.follow(compareCtx, raw, store); differs(err) {
				s.guard.fail(fmt.Errorf("the node will refuse to switch: %w", err))
			}
		}()
		// The check ends before the database closes.
		checkCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		defer func() { stop(); <-done }()
		go func() {
			defer close(done)
			defer s.guard.caught()
			for {
				height, err := flatswitch.Check(checkCtx, raw, s.dataDir, 1)
				if checkCtx.Err() != nil {
					return
				}
				if err != nil {
					s.progress.setChecked("the check of the flat copy failed, restart the node to try again: " + err.Error())
					s.logger.Error("the check of the flat copy failed", "error", err.Error())
					return
				}
				s.progress.setChecked("")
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
	defer s.guard.caught() // as above
	return journal.NewReplayer(s.journal, store, s.keys, imported).Follow(ctx)
}

// report logs how far the copy is behind the node, until it has caught up and
// again whenever it falls behind. It gives the copy up before the disk is full.
func (s *Shadow) report(ctx context.Context) {
	tick := time.NewTicker(reportEvery)
	defer tick.Stop()
	type position struct {
		height, base, node int64
		ok                 bool
	}
	positions, asking := make(chan position, 1), false
	var at position
	var seen, steps int64
	late, moved, warned := false, time.Now(), time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if err := s.checkFree(freeToKeep); err != nil {
			s.guard.fail(err)
			return
		}
		// These wait for a commit of the copy and for a write of the journal, which
		// can hang with their disk.
		if !asking {
			asking = true
			go func() {
				defer s.guard.caught()
				p := position{height: s.Height()}
				p.base, p.node, p.ok = s.journal.Range()
				positions <- p
			}()
		}
		select {
		case at = <-positions:
			asking = false
		case <-time.After(time.Second):
		}
		if blocks, node := s.sink.behind(); blocks > 0 {
			late = true
			s.logger.Info("blocks wait in memory for the journal of the flat copy", "blocks", blocks,
				"node_height", node, "copy_height", at.height)
			continue
		}
		height, base, node, ok := at.height, at.base, at.node, at.ok
		if now := s.imported.Load(); !ok || height >= node || height != seen || now != steps {
			seen, steps = height, now
			moved, warned = time.Now(), time.Now()
		} else if time.Since(warned) >= remindEvery {
			warned = time.Now()
			s.logger.Error("the flat copy stands still; the node is not affected. Restart the node if this goes on",
				"node_height", node, "copy_height", height, "for", time.Since(moved).Round(time.Second).String())
		}
		if !ok {
			continue
		}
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
		// source's height is at or above the journal's base.
		if err := s.journal.Wait(ctx, 0); err != nil {
			return types.CommitID{}, err
		}
		src, release, err := s.openSource(checkpointName, s.checkpoint)
		if err != nil {
			return types.CommitID{}, err
		}
		atStep("importing")
		res, err = live.Import(ctx, src, db, live.Options{Progress: func(p live.Progress) {
			s.imported.Add(1)
			s.logger.Debug("importing live state", "phase", p.Phase, "done", p.Done, "total", p.Total)
		}})
		if err := errors.Join(err, release()); err != nil {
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

// openSource returns a view of application.db that the running node cannot
// change. On Pebble it is the checkpoint that checkpoint makes as name. Release
// it after the last read.
func (s *Shadow) openSource(name string, checkpoint func(*pebble.DB) error) (
	src live.Source, release func() error, err error,
) {
	if level, ok := s.appDB.(levelBacked); ok {
		src, done, err := live.GoLevelDBSnapshot(level.DB())
		return src, func() error { done(); return nil }, err
	}
	if err := checkpoint(s.appDB.(pebbleBacked).DB()); err != nil {
		return nil, nil, err
	}
	db, err := s.open(name)
	if err != nil {
		return nil, nil, err
	}
	return db, db.Close, nil
}

// checkpoint links the source's current files into their own directory, once.
func (s *Shadow) checkpoint(source *pebble.DB) error {
	dir := s.path(checkpointName)
	if _, err := os.Stat(dir); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := source.Checkpoint(tmp, pebble.WithFlushedWAL()); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}
