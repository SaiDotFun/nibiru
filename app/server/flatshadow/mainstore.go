package flatshadow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// StoreFlag runs the application on the flat store instead of IAVL. It changes
// the app hash, so every validator has to switch at the same height.
const StoreFlag = "flat-store"

// OldHeightsFlag answers queries for heights before the switch from the node's
// old application.db.
const OldHeightsFlag = "flat-old-heights"

// usedFile exists once a node has opened the flat database as its state.
const usedFile = "flat-store.used"

// joinFile exists while a new node creates an empty flat database to join by
// state sync. It is written before the database and removed once usedFile is.
const joinFile = "flat-store.joining"

// OpenStore opens the flat database as the application's own. It must hold an
// adopted import, because an empty one would start a new chain. Only a node
// that joins by state sync may start empty; if it already has blocks, the
// handshake with consensus fails.
func OpenStore(dataDir string, stateSync bool, logger log.Logger) (dbm.DB, error) {
	s := &Shadow{dataDir: dataDir, logger: logger}
	if _, err := os.Stat(s.path(flatName)); err != nil {
		if !stateSync || !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("--%s: no imported state: %w", StoreFlag, err)
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil { // as Pebble does
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dataDir, joinFile), nil, 0o600); err != nil {
			return nil, err
		}
		if err := syncDir(dataDir); err != nil {
			return nil, err
		}
		atStep("joining")
	}
	if openPebble == nil {
		return nil, errors.New("this build cannot open Pebble databases (build tag pebbledb)")
	}
	w := newHistoryWorker(dataDir)
	opts := &pebble.Options{}
	if logger != nil {
		opts.Logger = activeLogger(logger, flatName)
	}
	opts.AddEventListener(pebble.EventListener{BackgroundError: func(err error) {
		if pebble.IsCorruptionError(err) {
			w.reject(fmt.Errorf("%w: background storage error: %w", live.ErrCopyCorrupt, err))
		} else if logger != nil {
			logger.Error("flat background error", "err", err)
		}
	}})
	db, err := openPebble(flatName, dataDir, opts)
	if err != nil {
		return nil, err
	}
	raw := db.(pebbleBacked).DB()
	if err := s.checkStore(db, raw, stateSync); err != nil {
		return nil, errors.Join(fmt.Errorf("--%s: %s: %w", StoreFlag, s.path(flatName), err), db.Close())
	}
	active, err := activationState(db)
	if errors.Is(err, errMissingActivation) {
		// Block a direct open without marking a failed comparison.
		// That marker authorizes replay of the last consensus result.
		if w.blocked.CompareAndSwap(false, true) {
			w.failed <- err
		}
		active = true
	} else if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := w.restoreRetry(db, raw); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := own(dataDir); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	s.logReplacement(raw)
	if active {
		w.startLiveCheck(raw, logger)
	} else {
		// Empty state sync or a verified import awaiting its first block.
		w.liveReady.Store(true)
	}
	return activeStore{database: db, worker: w, logger: logger}, nil
}

// AwaitingFirstBlock reports whether the switch is recorded but the
// first flat block has yet to commit. Call it on a database from OpenStore.
func AwaitingFirstBlock(db dbm.DB) (bool, error) {
	first, err := flatswitch.Recorded(db.(pebbleBacked).DB())
	if err != nil || first == 0 {
		return false, err
	}
	latest, err := latestHeight(db)
	return latest == first-1, err
}

var errMissingActivation = errors.New("flat commit has no activation or snapshot marker")

// U writes the active marker with its commit. A pending import ends at
// U-1 and a snapshot has its own marker instead.
func activationState(db dbm.DB) (bool, error) {
	if active, err := db.Has(multi.ActiveKey()); err != nil || active {
		return active, err
	}
	if restored, err := db.Has(multi.RestoredKey()); err != nil || restored {
		return restored, err
	}
	height, err := flatswitch.Recorded(db.(pebbleBacked).DB())
	if err != nil {
		return false, err
	}
	latest, err := latestHeight(db)
	if err == nil && (height != 0 || latest != 0) && latest != height-1 {
		return false, errMissingActivation
	}
	return false, err
}

// Keep the signer gate even if there is no frozen database to attach.
type activeStore struct {
	database
	logger log.Logger
	worker *historyWorker
}

func (db activeStore) Close() error {
	if db.worker.stopLive != nil {
		db.worker.stopLive()
		<-db.worker.liveDone
	}
	return db.database.Close()
}

func (db activeStore) DB() *pebble.DB { return db.database.(pebbleBacked).DB() }

// own records that the flat database is the node's state from here on. A crash
// between the steps leaves neither mark, which is right: no block has run, and
// the shadow refuses a database that it does not own.
func own(dataDir string) error {
	if err := os.Remove(filepath.Join(dataDir, ownedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	atStep("released")
	if err := os.WriteFile(filepath.Join(dataDir, usedFile), nil, 0o600); err != nil {
		return err
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	atStep("used")
	// usedFile decides from here on, also if a crash brings joinFile back.
	if err := os.Remove(filepath.Join(dataDir, joinFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// interruptedJoin reports whether flat.db is what OpenStore leaves when a new
// node stops before own. Nothing writes a record until then, so a database that
// has one, or that an import owns, came from somewhere else.
func interruptedJoin(dataDir string) (bool, error) {
	if started, err := exists(filepath.Join(dataDir, joinFile)); err != nil || !started {
		return false, err
	}
	s := &Shadow{dataDir: dataDir}
	if owned, err := s.owned(); err != nil {
		return false, err
	} else if owned {
		return false, fmt.Errorf("cannot continue state sync over the import in %s", s.path(flatName))
	}
	if openPebble == nil {
		return false, errors.New("state sync needs Pebble")
	}
	db, err := openPebble(flatName, dataDir, &pebble.Options{ReadOnly: true})
	if errors.Is(err, pebble.ErrDBDoesNotExist) {
		// Before CURRENT exists, Pebble cannot tell an interrupted
		// creation from a store whose manifest pointer was lost.
		entries, err := os.ReadDir(s.path(flatName))
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			name := entry.Name()
			temporary := (strings.HasPrefix(name, "CURRENT.") || strings.HasPrefix(name, "temporary.")) && strings.HasSuffix(name, ".dbtmp")
			if !entry.Type().IsRegular() || name != "LOCK" && !strings.HasPrefix(name, "MANIFEST-") && !temporary {
				return false, fmt.Errorf("cannot continue state sync over %s", filepath.Join(s.path(flatName), name))
			}
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	records, err := db.Iterator(nil, nil)
	if err != nil {
		return false, errors.Join(err, db.Close())
	}
	empty := !records.Valid()
	if err := errors.Join(records.Error(), records.Close(), db.Close()); err != nil {
		return false, err
	}
	if !empty {
		return false, fmt.Errorf("cannot continue state sync over the records in %s", s.path(flatName))
	}
	return true, nil
}

// RequireLocalnet keeps manual trials on local networks.
func RequireLocalnet(flag, genesisFile string) error {
	return requireFlatChain(flag, genesisFile, false)
}

// RequireStoreChain also admits a scheduled chain after startup has selected flat.
func RequireStoreChain(genesisFile string) error {
	return requireFlatChain(StoreFlag, genesisFile, true)
}

func requireFlatChain(flag, genesisFile string, scheduled bool) error {
	genesis, err := cmttypes.GenesisDocFromFile(genesisFile)
	if err != nil {
		return fmt.Errorf("--%s: read chain ID from genesis: %w", flag, err)
	}
	if scheduled {
		u, err := upgrades.FlatUpgrade(genesis.ChainID)
		if err != nil || u != nil {
			return err
		}
	}
	if !strings.HasPrefix(genesis.ChainID, "nibiru-localnet-") {
		return fmt.Errorf("--%s cannot be used on %s: it is not a localnet", flag, genesis.ChainID)
	}
	return nil
}

var errMissingStore = errors.New("which is missing: restore or mount it.")

// OwnsStore reports whether the node's state is in the flat database, so that
// application.db is out of date. An import that no node has started on does not
// count. A node killed between a switch and its first start on flat has no
// used file yet, so without one the record in the database decides. A used file
// without the database is an error, because application.db is out of date then
// too, for example while the disk with the flat database is not mounted.
func OwnsStore(dataDir string) (bool, error) {
	s := &Shadow{dataDir: dataDir}
	marker := filepath.Join(dataDir, usedFile)
	used, err := exists(marker)
	if err != nil {
		return false, err
	}
	found, err := exists(s.path(flatName))
	if err != nil {
		return false, err
	}
	if used && !found {
		return false, fmt.Errorf("%s says that this node's state is in %s, %w %s",
			marker, s.path(flatName), errMissingStore, WayBack(dataDir))
	}
	if used || !found {
		return used, nil
	}
	recorded, err := s.recorded()
	return recorded != 0, err
}

// replacedFile, inside the renamed store, says that its replacement is ready.
// Without it a leftover would let a later flat store that is only missing be
// replaced too.
const replacedFile = "replaced"

const joinAgain = "join the chain again by state sync, as a new node does, and keep priv_validator_state.json"

// WayBack tells the operator what to do about a damaged flat store that is the
// node's state. Renaming it is the explicit step: a store that is only missing,
// for example on a disk that is not mounted, is never replaced.
func WayBack(dataDir string) string {
	s := &Shadow{dataDir: dataDir}
	source, flag := "application.db, if that still has the state from before the switch,", "the same --"+SwitchFlag
	// A start after its deletion has made an empty one.
	if height, err := oldHeight(dataDir); errors.Is(err, os.ErrNotExist) || err == nil && height == 0 {
		return "If its state is damaged, it cannot be built again here, because this node has no application.db " +
			"with the state from before the switch: " + joinAgain
	} else if err == nil {
		source = fmt.Sprintf("application.db, which ends at height %d,", height)
		flag = fmt.Sprintf("--%s=%d", SwitchFlag, height+1)
	}
	first := ""
	if taken, _ := exists(s.path(damagedName)); taken {
		first = fmt.Sprintf("first move %s away, which is left from an earlier replacement "+
			"(if the damaged store was moved into it, take that out), then ", s.path(damagedName))
	}
	return fmt.Sprintf("If its state is damaged and this node switched with --%s, the node can build it again from "+
		"%s and the blocks since the switch, as long as neither was deleted or pruned: %srename %s to %s "+
		"and start the node with %s. If the chain was upgraded since the switch, start with the program "+
		"from before the upgrade. Otherwise %s",
		SwitchFlag, source, first, s.path(flatName), s.path(damagedName), flag, joinAgain)
}

// oldHeight is the last height in application.db, which a switched node leaves at
// the one before the switch. It fails while a process has the database open.
func oldHeight(dataDir string) (height int64, err error) {
	db, err := OpenFrozen(dataDir)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	source, err := openSource(db, log.NewNopLogger())
	return source.last.Version, err
}

// recovering reports whether the operator has renamed a damaged flat store and
// its replacement has not finished. The used file stays, so that the node cannot
// run on application.db meanwhile, and only claim marks the replacement as owned.
func (s *Shadow) recovering() (bool, error) {
	if asked, err := s.replacementAsked(); err != nil || !asked {
		return false, err
	}
	if found, err := exists(s.path(flatName)); err != nil || !found {
		return err == nil, err
	}
	if owned, err := s.owned(); err != nil || !owned {
		return false, err
	}
	recorded, err := s.recorded()
	return recorded == 0 && err == nil, err
}

// replacementAsked reports whether the operator has renamed the node's store
// and no replacement has been finished since. It looks only at the files.
func (s *Shadow) replacementAsked() (bool, error) {
	for _, path := range []string{filepath.Join(s.dataDir, usedFile), s.path(damagedName)} {
		if ok, err := exists(path); err != nil || !ok {
			return false, err
		}
	}
	done, err := exists(filepath.Join(s.path(damagedName), replacedFile))
	return !done && err == nil, err
}

// keepDamaged records that a renamed store has a replacement and leaves its
// removal to the operator.
func (s *Shadow) keepDamaged() error {
	dir := s.path(damagedName)
	if ok, err := exists(dir); err != nil || !ok {
		return err
	}
	done := filepath.Join(dir, replacedFile)
	if ok, err := exists(done); err != nil {
		return err
	} else if !ok {
		if err := os.WriteFile(done, nil, 0o600); err != nil {
			return err
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// Report the replacement's coverage on every open, including after a restart.
// The damaged store may be the only remaining copy of earlier heights.
func (s *Shadow) logReplacement(raw *pebble.DB) {
	dir := s.path(damagedName)
	if s.logger == nil {
		return
	}
	if marked, err := exists(filepath.Join(dir, replacedFile)); err != nil || !marked {
		return
	}
	var size int64
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			size += info.Size()
		}
		return err
	})
	if err != nil { // it is damaged, and the node does not need it
		s.logger.Error("cannot read the size of the replaced flat store", "path", dir, "err", err)
	}
	const keep = "the damaged flat store has been replaced. Keep its directory because it may hold older heights"
	coverage, err := history.ReadCoverage(raw)
	if err != nil || coverage.Oldest == 0 {
		s.logger.Info(keep, "path", dir, "bytes", size, "oldest_flat", "unknown")
		return
	}
	message := keep
	if coverage.Oldest == 1 {
		message = "the damaged flat store has been replaced. Its directory may be removed"
	}
	s.logger.Info(message, "path", dir, "bytes", size, "oldest_flat", coverage.Oldest)
}

func (s *Shadow) checkStore(db dbm.DB, raw *pebble.DB, stateSync bool) error {
	if discarded, err := snapshot.DiscardUnfinished(raw); err != nil {
		return err
	} else if discarded {
		s.logger.Info("discarded an unfinished snapshot restore", "path", s.path(flatName))
	}
	height, err := latestHeight(db)
	if err != nil {
		return err
	}
	if height == 0 {
		if stateSync {
			return nil // loading the store refuses an unfinished import
		}
		return errors.New("no adopted state; import it first")
	}
	owned, err := s.owned()
	if err != nil || !owned {
		return err
	}
	if recorded, err := flatswitch.Recorded(raw); err != nil || recorded != 0 {
		return err // a finished switch
	}
	if err := s.refuseDiffers(); err != nil {
		return err
	}
	// A copy that followed the node reports a flat hash for its last height,
	// where the next header carries the IAVL hash.
	res, err := live.Completed(db)
	if err != nil {
		return err
	}
	if res == nil || height > res.Height {
		return fmt.Errorf("the copy made by --%s is at height %d, past its import; move it away and import again", Flag, height)
	}
	return nil
}

// database is a name for the embedded field that leaves DB to the method below.
type database = dbm.DB

// withFrozen is the flat database together with the IAVL database that the node
// ran on before the switch.
type withFrozen struct {
	database
	raw             *pebble.DB
	frozen          dbm.DB
	worker          *historyWorker
	optionalHistory bool
}

func (db withFrozen) DB() *pebble.DB { return db.raw }

func (db withFrozen) Close() error {
	db.worker.stop()
	return errors.Join(db.database.Close(), db.frozen.Close())
}

// WithOldHeights adds the node's application.db, read-only, to a database from
// OpenStore. StoreOption then answers heights before the switch from it. Do not
// use it with a guard: these files are the node's own.
func WithOldHeights(db dbm.DB, dataDir string) (dbm.DB, error) {
	backed, ok := db.(pebbleBacked)
	if !ok {
		return nil, fmt.Errorf("--%s needs Pebble, not %T", OldHeightsFlag, db)
	}
	frozen, err := OpenFrozen(dataDir)
	if err != nil {
		return nil, fmt.Errorf("--%s: the node's old application.db: %w", OldHeightsFlag, err)
	}
	return withFrozen{database: db, raw: backed.DB(), frozen: frozen}, nil
}

// A failed IAVL open or router check does not prove the repair source is gone.
type fallbackStore struct {
	*multi.Store
	base int64
}

func (s *fallbackStore) ReplayBaseHeight() int64 { return s.base }

// BaseApp finds this method by its name, on the store that StoreOption sets.
var (
	_ interface{ TakeReadFailure() error } = (*fallbackStore)(nil)
	_ interface{ TakeReadFailure() error } = (*historyStore)(nil)
)

// StoreOption makes a BaseApp use the flat store on a database from OpenStore.
// Pass it to NewNibiruApp before the options that configure the store.
func StoreOption(db dbm.DB, logger log.Logger) (func(*baseapp.BaseApp), error) {
	backed, ok := db.(pebbleBacked)
	if !ok {
		return nil, fmt.Errorf("--%s needs Pebble, not %T", StoreFlag, db)
	}
	store := multi.NewStore(backed.DB(), logger)
	if w := workerFor(db); w != nil && w.historyUnavailable {
		first, err := flatswitch.Recorded(backed.DB())
		if err != nil {
			return nil, errors.Join(err, store.Close())
		}
		return func(app *baseapp.BaseApp) { app.SetCMS(&fallbackStore{store, max(0, first-1)}) }, nil
	}
	if _, ok := db.(withFrozen); !ok && store.RetainReplayBlocks() {
		logger.Error("frozen IAVL unavailable during comparison, retaining flat history and replay blocks until the source returns")
	}
	if old, ok := db.(withFrozen); ok {
		routed, err := router.NewStore(store, old.raw, old.frozen, logger)
		if err != nil && old.optionalHistory {
			if store.RetainReplayBlocks() {
				return nil, errors.Join(fmt.Errorf("%w: %s", ErrComparisonSource, restoreComparisonSource), err, store.Close())
			}
			logger.Error("retained IAVL history failed validation, using flat state only", "err", err)
			return func(app *baseapp.BaseApp) { app.SetCMS(&fallbackStore{store, old.worker.source.replayBase.Load()}) }, nil
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("--%s: %w", OldHeightsFlag, err), store.Close())
		}
		if old.worker != nil {
			active, err := old.Get(multi.ActiveKey())
			if err != nil {
				return nil, errors.Join(err, store.Close())
			}
			indexed := &historyStore{Store: routed, db: old, logger: logger}
			if active != nil {
				indexed.start()
			}
			return func(app *baseapp.BaseApp) {
				app.SetCMS(indexed)
			}, nil
		}
		return func(app *baseapp.BaseApp) { app.SetCMS(routed) }, nil
	}
	return func(app *baseapp.BaseApp) { app.SetCMS(store) }, nil
}

// CloseStore returns the function that closes app's flat store, to call before
// its database closes. It fails if the app does not use one.
func CloseStore(app any) (func() error, error) {
	if a, ok := app.(App); ok {
		// The IAVL store has no Close.
		if store, ok := a.GetBaseApp().CommitMultiStore().(io.Closer); ok {
			return store.Close, nil
		}
	}
	return nil, errors.New("--" + StoreFlag + ": the application did not select the flat store")
}

// CheckJoin runs before opening RPC listeners. State sync goes on from a complete
// restore. Any other state has lost its consensus data, for example that of a
// node that switched at the upgrade. Never discard it or restore over it.
func CheckJoin(store types.CommitMultiStore) error {
	last := store.LastCommitID()
	if last.Version == 0 {
		return nil
	}
	restored, err := store.(interface {
		RestoredCommit() (types.CommitID, error)
	}).RestoredCommit()
	if err != nil {
		return fmt.Errorf("read the restore record: %w", err)
	}
	if restored.Version != last.Version || !bytes.Equal(restored.Hash, last.Hash) {
		return fmt.Errorf("consensus needs state sync but flat.db already has height %d; restore matching consensus data or %s", last.Version, joinAgain)
	}
	return nil
}

// SnapshotHeader passes verified block time to the store restoring the snapshot.
func SnapshotHeader(cms types.CommitMultiStore) func(int64, []byte, time.Time) {
	store, ok := cms.(interface {
		SetSnapshotHeader(int64, []byte, time.Time)
	})
	if !ok {
		return nil
	}
	return store.SetSnapshotHeader
}
