package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// SwitchFlag is the first height that runs on the flat store. The node stops
// below it and switches at its next start.
const SwitchFlag = "flat-switch-height"

// atStep is a hook for tests that kill the process between two steps.
var atStep = func(string) {}

func (s *Shadow) noRecoverySource() error {
	return fmt.Errorf("%s exists, so the flat store is being replaced, but application.db has no state "+
		"to build it from: %s", s.path(damagedName), joinAgain)
}

func ScheduledEnabled() bool {
	for _, u := range upgrades.AllUpgrades {
		if u.FlatStore != nil {
			return true
		}
	}
	return false
}

// ConsensusTip returns the saved commit if flat needs a different source.
type ConsensusTip func(flatHeight int64, flatHash []byte) (height int64, hash []byte, err error)

// ReplayCheck checks retained blocks for a damaged active store. For a
// predecessor that executed U on IAVL it also receives the two IAVL hashes,
// but only after the switch has been verified and recorded. parent then reads
// the unverified header of block first-1 from retained IAVL. For a flat
// recovery copy before and parent are nil and stale is the hash to check at first.
type ReplayCheck func(first int64, before, stale []byte, parent func() (tmproto.Header, error)) error

func ChooseActivation(ctx context.Context, dataDir, chainID string, stateSync bool, tip ConsensusTip, openApp func() (dbm.DB, error), logger log.Logger, checkReplay ReplayCheck) (bool, error) {
	u, err := upgrades.FlatUpgrade(chainID)
	if err != nil {
		return false, err
	}
	if u == nil {
		// A finished switch still selects the store.
		return newChooser(dataDir, logger).chooseStore(ctx, 0, openApp, nil, nil)
	}
	s := newChooser(dataDir, logger)
	s.tip = tip
	if backup, err := exists(s.path(rescueName)); err != nil {
		return false, err
	} else if backup {
		if used, err := exists(filepath.Join(dataDir, usedFile)); err != nil {
			return false, err
		} else if used {
			return s.chooseStore(ctx, 0, openApp, u, checkReplay)
		}
	}
	if join, err := snapshotJoin(dataDir, stateSync); join || err != nil {
		return join, err
	}
	return s.chooseStore(ctx, 0, openApp, u, checkReplay)
}

// A new state-sync peer has no IAVL upgrade to execute. Never mistake a
// partial import, a missing disk or an old validator home for a fresh peer.
func snapshotJoin(dir string, enabled bool) (bool, error) {
	// Only a definitely absent old store permits a fresh join. An
	// inaccessible one must not preempt the durable flat switch below.
	if _, err := os.Lstat(filepath.Join(dir, "application.db")); !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	used, err := exists(filepath.Join(dir, usedFile))
	if err != nil {
		return false, err
	}
	found, err := exists(filepath.Join(dir, "flat.db"))
	if err != nil {
		return false, err
	}
	fresh := !found && !used
	if found && !used && enabled {
		if fresh, err = interruptedJoin(dir); err != nil {
			return false, err
		}
	}
	if fresh && enabled {
		for _, file := range []string{"state.db", "blockstore.db", damagedName + ".db"} {
			if present, err := exists(filepath.Join(dir, file)); present || err != nil {
				return false, fmt.Errorf("cannot start empty state sync over %s", file)
			}
		}
		return true, nil
	}
	if !used || !found {
		return false, nil
	}
	if openPebble == nil {
		return false, errors.New("state sync needs Pebble")
	}
	db, err := openPebble(flatName, dir, &pebble.Options{ReadOnly: true})
	if err != nil {
		return false, err
	}
	restored, getErr := db.Get(multi.RestoredKey())
	latest, readErr := latestHeight(db)
	if err := errors.Join(getErr, readErr, db.Close()); err != nil {
		return false, err
	}
	if restored == nil {
		return enabled && latest == 0, nil
	}
	if len(restored) != 8 || binary.BigEndian.Uint64(restored) == 0 || binary.BigEndian.Uint64(restored) > uint64(latest) {
		return false, errors.New("inconsistent verified snapshot height")
	}
	return true, nil
}

func newChooser(dataDir string, logger log.Logger) *Shadow {
	return &Shadow{dataDir: dataDir, logger: logger.With("module", "flatswitch")}
}

// chooseStore decides which store the node starts on and finishes a switch that
// is due. The record that flatswitch.Finish writes last is what decides. After a
// crash anywhere before it the node belongs to IAVL, and the next call starts
// over. An activation takes height from its committed plan. Only the staged
// trials pass one.
func (s *Shadow) chooseStore(ctx context.Context, height int64, openApp func() (dbm.DB, error), activation *upgrades.Upgrade, checkReplay ReplayCheck) (flat bool, err error) {
	dataDir := s.dataDir
	if err := os.RemoveAll(s.path(discardedName)); err != nil {
		return false, err
	}
	defer func() {
		if flat && err == nil {
			// Only the copy needed these. The checkpoints hold on to old tables.
			for _, name := range []string{"flat-verify-checkpoint", checkpointName + ".db", compareName + ".db", journalDir} {
				err = errors.Join(err, os.RemoveAll(filepath.Join(dataDir, name)))
			}
			err = errors.Join(err, s.keepDamaged())
		}
	}()
	var imported types.CommitInfo
	recorded, err := s.recorded()
	if activation != nil {
		used, statErr := exists(filepath.Join(dataDir, usedFile))
		if statErr != nil {
			return false, statErr
		}
		// A missing mount or a temporary open error is not corruption.
		failed, statErr := ComparisonMarked(dataDir)
		if statErr != nil {
			return false, statErr
		}
		// On restart the switch record can be intact while a data block
		// is unreadable. Check even if both repair sources are unavailable.
		// A temporary read failure is not damage.
		backup, backupErr := exists(s.path(rescueName))
		if backupErr != nil {
			return false, backupErr
		}
		if err == nil && recorded != 0 && !failed {
			err = s.checkTables(ctx, true)
		}
		if used && backup && err == nil && recorded == 0 && !failed {
			// A completed snapshot join has no switch record.
			var joined bool
			joined, err = snapshotJoin(dataDir, false)
			if err == nil && joined {
				err = s.checkTables(ctx, true)
				if err == nil {
					return true, nil
				}
			}
		}
		missing := used && backup && err == nil && recorded == 0
		if missing || s.damagedCopy(err) || (used && recorded != 0 && failed) {
			if used && backup {
				restoreErr := s.restoreRepairState(ctx, checkReplay)
				if restoreErr == nil {
					return true, nil
				}
				err = errors.Join(err, restoreErr)
				if ctx.Err() != nil || checkReplay == nil {
					return false, errors.Join(err, ctx.Err())
				}
				s.logger.Error("checking retained IAVL after flat restore failed", "err", restoreErr)
			}
			if recoverErr := s.recoverUnreadable(used, activation, checkReplay); recoverErr != nil {
				return false, errors.Join(err, recoverErr)
			}
			recorded, err = 0, nil
		}
	}
	if err != nil {
		return false, err
	}
	recovering, err := s.recovering()
	if err != nil || recorded == 0 && height == 0 && !recovering && activation == nil {
		return false, err
	}
	if recovering {
		s.logger.Info("replacing the damaged flat store; keep the renamed one until the log says that it has been replaced",
			"renamed", s.path(damagedName))
	} else if used, err := OwnsStore(dataDir); err != nil {
		return false, err
	} else if used && recorded == 0 {
		return false, fmt.Errorf("--%s: this node already runs on %s", SwitchFlag, s.path(flatName))
	}
	var tip int64
	var hash []byte
	var active []byte
	if activation != nil && recorded != 0 {
		db, err := openPebble(flatName, dataDir, &pebble.Options{ReadOnly: true})
		if err != nil {
			return false, err
		}
		active, err = db.Get(multi.ActiveKey())
		if err == nil && active == nil {
			var raw []byte
			raw, err = db.Get(multi.SourceKey())
			if err == nil {
				err = imported.Unmarshal(raw)
			}
		}
		if err == nil && s.tip != nil {
			// A record without an active block proves only the old IAVL
			// root. Its successor can agree even if that plan was skipped.
			id := types.CommitID{Version: imported.Version}
			if active != nil {
				id, err = flatTip(db)
			}
			if err == nil {
				tip, hash, err = s.tip(id.Version, id.Hash)
			}
		}
		if err = errors.Join(err, db.Close()); err != nil {
			return false, err
		}
		if active != nil {
			if len(active) != 8 || binary.BigEndian.Uint64(active) != uint64(recorded) {
				return false, errors.New("flat activation and switch heights differ")
			}
			if tip == 0 {
				return true, nil
			}
		}
	}
	// Opening a missing application.db creates a new empty one. After a
	// switch the operator may have removed it deliberately.
	if (recorded != 0 || recovering) && activation == nil {
		if ok, err := exists(s.path("application")); err != nil {
			return false, err
		} else if !ok {
			if recovering {
				return false, s.noRecoverySource()
			}
			side, err := flatswitch.Choose(recorded, height, 0)
			return side == flatswitch.Flat, err
		}
	}
	if activation != nil && (recorded != 0 || recovering) {
		openApp = func() (dbm.DB, error) { return OpenFrozen(dataDir) }
	}
	appDB, err := openApp()
	if active != nil && errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, appDB.Close()) }()
	if activation != nil && recorded > 1 {
		// The switch was saved but U has not committed. If only s/latest
		// was lost, the import still identifies the exact predecessor.
		last, readErr := rootmulti.ReadLatestVersion(appDB)
		if active != nil {
			if readErr != nil {
				return false, readErr
			}
			if last != tip {
				return true, nil
			}
		}
		if readErr != nil || last == 0 {
			appDB = retainedSource{DB: appDB, height: recorded - 1}
		}
	}
	source, err := openSource(appDB, s.logger)
	if err != nil {
		return false, err
	}
	if activation != nil {
		replace := recorded > 0 && tip >= recorded && source.last.Version == tip
		if replace && (len(hash) == 0 || !bytes.Equal(hash, source.last.Hash)) {
			return false, fmt.Errorf("IAVL commit at %d differs from consensus", tip)
		}
		height, err = authorizeActivation(dataDir, source, activation)
		if err != nil {
			return false, err
		}
		if replace && height == tip+1 {
			// Consensus still names the IAVL root immediately before this
			// plan. Retain the older switch and import the agreed state.
			used, err := exists(filepath.Join(dataDir, usedFile))
			if err != nil {
				return false, err
			}
			if err := s.preserveCopy(used); err != nil {
				return false, err
			}
			recorded = 0
		}
		if recorded != 0 && recorded != height {
			return false, fmt.Errorf("unfinished switch at %d lacks a matching scheduled upgrade", recorded)
		}
		var stale []byte
		if height != 0 && source.last.Version >= height {
			info, err := source.GetCommitInfo(height - 1)
			if err != nil {
				return false, fmt.Errorf("cannot recover before skipped upgrade %d: %w", height, err)
			}
			s.logger.Info("replaying from the last pre-upgrade IAVL commit", "height", height-1, "iavl_tip", source.last.Version)
			if checkReplay != nil && source.last.Version != height {
				return false, fmt.Errorf("IAVL has advanced past mandatory block %d to %d", height, source.last.Version)
			}
			stale = source.last.Hash
			source.last = info.CommitID()
		}
		if recorded > 1 && (imported.Version != recorded-1 || source.last.Version != imported.Version ||
			!bytes.Equal(source.last.Hash, imported.Hash())) {
			return false, errors.New("frozen commit differs from the recorded import")
		}
		if height != 0 {
			// A restored application.db can end at U-1 even though
			// consensus already saved U. Check after the verified switch.
			if checkReplay != nil && (!recovering || stale != nil) {
				defer func() {
					if flat && err == nil {
						if replayErr := checkReplay(height, source.last.Hash, stale, func() (tmproto.Header, error) {
							return headerAt(appDB, height-1)
						}); replayErr != nil {
							flat, err = false, replayErr
						}
					}
				}()
			}
			s.logger.Info("authorized scheduled flat upgrade", "height", height, "iavl_hash", fmt.Sprintf("%X", source.last.Hash))
		}
	}
	if recovering && source.last.Version == 0 {
		return false, s.noRecoverySource()
	}
	if recovering && height != source.last.Version+1 {
		// Any other height would run blocks on application.db that this node has
		// run on the flat store, and so spoil the state it recovers from.
		return false, fmt.Errorf("%s exists, so the flat store is being replaced: start the node with --%s=%d, "+
			"the height after the last one in application.db", s.path(damagedName), SwitchFlag, source.last.Version+1)
	}
	side, err := flatswitch.Choose(recorded, height, source.last.Version)
	if err != nil || side != flatswitch.Pending {
		return side == flatswitch.Flat, err
	}

	if activation == nil {
		return s.switchCopy(ctx, appDB, source, height)
	}
	s.logger.Info("switching to the flat store", "height", height)
	err = s.refuseDiffers()
	if err == nil {
		err = s.finish(ctx, source, height, !recovering)
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
			return false, err
		}
		// An interrupted import can resume. A bad or unowned copy cannot.
		found, statErr := exists(s.path(flatName))
		if statErr != nil {
			return false, statErr
		}
		resume := false
		if found && errors.Is(err, flatswitch.ErrNotReady) && !s.damagedCopy(err) {
			owned, ownErr := s.owned()
			if ownErr != nil {
				return false, ownErr
			}
			if owned {
				var readErr error
				resume, readErr = s.importing(source.last)
				if readErr != nil && !s.damagedCopy(readErr) && !errors.Is(readErr, pebble.ErrDBDoesNotExist) {
					return false, readErr
				}
			}
		}
		isolate := func() error {
			if err := s.preserveCopy(false); err != nil {
				return err
			}
			return s.claim()
		}
		if !resume && (found || s.refuseDiffers() != nil) {
			if keepErr := isolate(); keepErr != nil {
				return false, errors.Join(err, keepErr)
			}
		}
		s.logger.Error("importing the stopped application again", "reason", err.Error())
		err = s.rebuild(ctx, appDB, source, !recovering)
		// A failed marker or read-back belongs to the destination. Retry
		// once from empty, never for a source error or interrupted write.
		if errors.Is(err, live.ErrCopyCorrupt) && ctx.Err() == nil {
			if keepErr := isolate(); keepErr != nil {
				return false, errors.Join(err, keepErr)
			}
			s.logger.Error("replacing damaged partial import", "reason", err)
			err = s.rebuild(ctx, appDB, source, !recovering)
		}
		if err == nil {
			err = s.finish(ctx, source, height, !recovering)
		}
		if err != nil {
			if errors.Is(err, errLowDisk) || errors.Is(err, syscall.ENOSPC) {
				return false, fmt.Errorf("free disk space for mandatory upgrade at %d: %w", height, err)
			}
			return false, fmt.Errorf("mandatory upgrade at %d failed verification after rebuild: %w", height, err)
		}
	}
	atStep("finished")
	return true, nil
}

func flatTip(db dbm.DB) (types.CommitID, error) {
	height, err := latestHeight(db)
	if err != nil {
		return types.CommitID{}, err
	}
	store := multi.NewStore(db.(pebbleBacked).DB(), log.NewNopLogger())
	info, err := store.GetCommitInfo(height)
	if err != nil {
		return types.CommitID{}, err
	}
	if info.Version != height || height <= 0 {
		return types.CommitID{}, errors.New("flat commit height mismatch")
	}
	return info.CommitID(), nil
}

// recorded is the height of a finished switch, or 0.
func (s *Shadow) recorded() (height int64, err error) {
	if ok, err := exists(s.path(flatName)); err != nil || !ok {
		return 0, err
	}
	defer func() {
		if err != nil {
			advice := "Move the directory away only if it never has"
			if used, _ := exists(filepath.Join(s.dataDir, usedFile)); used {
				advice = WayBack(s.dataDir)
			}
			err = fmt.Errorf("cannot read from %s whether this node has switched to the flat store: %w. %s",
				s.path(flatName), err, advice)
		}
	}()
	if openPebble == nil {
		return 0, errors.New("this build cannot open Pebble databases (build tag pebbledb)")
	}
	// Read-only, because a node on IAVL must not depend on writes to the copy.
	db, err := openPebble(flatName, s.dataDir, &pebble.Options{ReadOnly: true})
	if errors.Is(err, pebble.ErrDBDoesNotExist) {
		// Pebble makes the directory before the database, and a crash can come
		// between them. No block has run on it then, unless the used file says
		// so: that is the empty mount point of a disk that is not mounted.
		used, usedErr := exists(filepath.Join(s.dataDir, usedFile))
		asked, askedErr := s.replacementAsked()
		if usedErr == nil && !used && s.lostCurrent() {
			// State sync may have been turned off after creating the
			// first manifest. A never-adopted join has no switch record.
			if fresh, joinErr := interruptedJoin(s.dataDir); joinErr != nil || fresh {
				return 0, joinErr
			}
		}
		if usedErr == nil && askedErr == nil && (!used || asked) && !s.lostCurrent() {
			return 0, nil
		}
	}
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return flatswitch.Recorded(db.(pebbleBacked).DB())
}

// stoppedApp reads the commits of an IAVL store without loading its trees.
type stoppedApp struct {
	*rootmulti.Store
	db   dbm.DB
	last types.CommitID
}

func (a stoppedApp) LastCommitID() types.CommitID { return a.last }

func openSource(db dbm.DB, logger log.Logger) (stoppedApp, error) {
	if started, err := db.Has([]byte(deletesKey)); err != nil {
		return stoppedApp{}, err
	} else if started {
		return stoppedApp{}, errors.New("application.db has released heights after flat.db passed its comparison, " +
			"so flat.db cannot be built from it: " + joinAgain)
	}
	a := stoppedApp{Store: rootmulti.NewStore(db, logger), db: db}
	height, err := rootmulti.ReadLatestVersion(db)
	if err != nil {
		return a, fmt.Errorf("application height: %w", err)
	}
	if height == 0 {
		return a, nil
	}
	info, err := a.GetCommitInfo(height)
	if err != nil {
		return a, fmt.Errorf("height %d: %w", height, err)
	}
	a.last = info.CommitID()
	return a, nil
}

func notReady(err error) error { return fmt.Errorf("%w: %w", flatswitch.ErrNotReady, err) }

// Never mistake an empty mount point for a damaged database. A regular
// manifest is evidence that Pebble already initialized this directory.
func (s *Shadow) lostCurrent() bool {
	dir := s.path(flatName)
	file, err := os.Lstat(filepath.Join(dir, "CURRENT"))
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !file.Mode().IsRegular() || file.Size() != 0) {
		return false
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), "MANIFEST-") && file.Type().IsRegular() {
			return true
		}
	}
	return false
}

// Pebble v1.1.5 checkConsistency formats table errors into one string,
// losing the error type. Match only its missing and wrong-size diagnostics.
// With our default format CURRENT distinguishes a missing file inside
// the database from an unmounted disk.
func (s *Shadow) damagedCopy(err error) bool {
	if err == nil || errors.Is(err, os.ErrPermission) {
		return false
	}
	if pebble.IsCorruptionError(err) {
		return true
	}
	if errors.Is(err, pebble.ErrDBDoesNotExist) || strings.Contains(err.Error(), "pebble: CURRENT file for DB ") && strings.Contains(err.Error(), " is empty") {
		return s.lostCurrent()
	}
	msg := err.Error()
	missing := errors.Is(err, os.ErrNotExist) || strings.Contains(msg, "(type 2) unknown to the objstorage provider: file does not exist")
	wrongSize := strings.Contains(msg, "object size mismatch (") &&
		strings.Contains(msg, "(disk) !=") && strings.Contains(msg, "(MANIFEST)")
	if !missing && !wrongSize {
		return false
	}
	current, statErr := os.Lstat(filepath.Join(s.path(flatName), "CURRENT"))
	return statErr == nil && current.Mode().IsRegular()
}

func (s *Shadow) finish(ctx context.Context, source stoppedApp, height int64, allowDirect bool) (err error) {
	if err := s.claim(); err != nil {
		return err
	}
	if ok, err := exists(s.path(flatName)); err != nil {
		return err
	} else if !ok {
		return notReady(errors.New("there is no copy"))
	}
	if err := s.checkTables(ctx, false); s.damagedCopy(err) || errors.Is(err, pebble.ErrDBDoesNotExist) {
		return notReady(err)
	} else if err != nil {
		return fmt.Errorf("%w. If the disk cannot read the copy, move %s away and the next start imports again",
			err, s.path(flatName))
	}
	db, raw, err := s.openFlat()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	imported, err := live.Completed(db)
	if err != nil {
		return notReady(err)
	}
	if latest, err := latestHeight(db); err != nil {
		return notReady(err)
	} else if imported == nil || latest == 0 {
		return notReady(errors.New("its import is not complete"))
	}
	for _, store := range imported.Stores {
		s.keys = append(s.keys, types.NewKVStoreKey(store.Name))
	}
	defer func() { s.keys = nil }()
	s.pruning = func(store *multi.Store) {
		store.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	}
	store, err := s.load(raw)
	if err != nil {
		return notReady(err)
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	j, err := journal.Open(filepath.Join(s.dataDir, journalDir), nil)
	if err != nil {
		return notReady(err)
	}
	defer func() { err = errors.Join(err, j.Close()) }()
	atStep("finishing")
	started := time.Now()
	s.logger.Info("checking stopped flat store", "height", height)
	err = flatswitch.Finish(ctx, flatswitch.Copy{
		DB: raw, Store: store, Journal: j, Keys: s.keys,
		Imported: types.CommitID{Version: imported.Height, Hash: imported.AppHash},
		Check: func(ctx context.Context, height int64) error {
			if done, err := s.comparedBefore(ctx, source.db, raw, imported.Height, height); err != nil {
				return err
			} else if done {
				atStep("verified")
				return nil
			}
			// checkStopped scans every record unless a saved mark lets it
			// advance incrementally. Recheck the live records in that case.
			if _, err := verify.Load(raw); err == nil {
				s.logger.Info("scanning all flat records despite a saved verification mark", "height", height)
				if _, err := verify.Check(ctx, raw, runtime.GOMAXPROCS(0)); err != nil {
					return err
				}
			} else if !errors.Is(err, verify.ErrNoMark) {
				return err
			}
			// The importer publishes Direct with the verified summaries. After
			// a restart the full flat scan above still precedes this hold.
			// Older copies, staged imports and repairs compare while stopped.
			if allowDirect && imported.Direct && imported.Height == height {
				atStep("holding")
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := prune.HoldComparison(raw, height); err != nil {
					return err
				}
				atStep("verified")
				return ctx.Err()
			}
			s.logger.Info("comparing flat and IAVL store summaries", "height", height, "elapsed", time.Since(started))
			if err := s.compareWhole(ctx, source.db, raw, source.last); err != nil {
				return err
			}
			s.logger.Info("flat comparison complete", "height", height, "elapsed", time.Since(started))
			atStep("verified")
			return nil
		},
	}, source, height)
	return importAfter(err)
}

// importAfter lets a damaged table of the copy lead to a new import. A difference
// must not, also if it carries a failed read of the keys that differ.
func importAfter(err error) error {
	if !differs(err) && (pebble.IsCorruptionError(err) || errors.Is(err, live.ErrCopyCorrupt)) {
		return notReady(err)
	}
	return err
}

// rebuild replaces the copy by an import of the stopped application. An import
// of the same height that a crash interrupted continues.
func (s *Shadow) rebuild(ctx context.Context, appDB dbm.DB, source stoppedApp, direct bool) (err error) {
	resume, err := s.importing(source.last)
	if err != nil {
		return err
	}
	if err := s.checkFree(importReserve); err != nil {
		return err
	}
	if !resume {
		if err := s.discard(); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(s.dataDir, journalDir)); err != nil {
		return err
	}
	atStep("discarded")
	info, err := source.GetCommitInfo(source.last.Version)
	if err != nil {
		return err
	}
	db, raw, err := s.openFlat()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var phase string
	var started time.Time
	if _, err := live.Import(ctx, appDB, db, live.Options{Height: info.Version, Direct: direct, BeforeWrite: func(n int64) error {
		return s.checkFree(importReserve + uint64(n))
	}, Progress: func(p live.Progress) {
		atStep("import " + p.Phase)
		if phase != p.Phase || started.IsZero() {
			phase = p.Phase
			started = time.Now()
		}
		elapsed := time.Since(started)
		eta := "estimating"
		if p.Done == p.Total && p.Total > 0 {
			eta = "0s"
		} else if p.Done > 0 && p.Total > p.Done && elapsed >= time.Second {
			eta = time.Duration(float64(elapsed) * float64(p.Total-p.Done) / float64(p.Done)).Round(time.Second).String()
		}
		percent := float64(0)
		if p.Total > 0 {
			percent = 100 * float64(p.Done) / float64(p.Total)
		}
		s.logger.Info("flat import", "phase", p.Phase, "source_bytes", p.Bytes, "records", p.Done, "total", p.Total, "percent", percent, "elapsed", elapsed, "phase_eta", eta)
	}}); err != nil {
		return err
	}
	atStep("imported")
	if _, err := multi.Adopt(raw, info.Version, info.Timestamp); err != nil {
		return err
	}
	atStep("adopted")
	return nil
}

// importing reports whether the copy is an unadopted import of commit.
func (s *Shadow) importing(commit types.CommitID) (resume bool, err error) {
	if ok, err := exists(s.path(flatName)); err != nil || !ok {
		return false, err
	}
	db, _, err := s.openFlat()
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	latest, err := db.Get(history.LatestKey())
	if err != nil || latest != nil {
		return false, err
	}
	raw, err := db.Get(multi.SourceKey())
	if err != nil || raw == nil {
		return false, err
	}
	var info types.CommitInfo
	return info.Unmarshal(raw) == nil && info.Version == commit.Version && bytes.Equal(info.Hash(), commit.Hash), nil
}

// A crash may have left flat-rejected empty and the first copy in a
// suffixed directory. Keep one full rejected copy for diagnosis.
func (s *Shadow) hasRejectedCopy() (bool, error) {
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || (entry.Name() != "flat-rejected" && !strings.HasPrefix(entry.Name(), "flat-rejected-")) {
			continue
		}
		if found, err := exists(filepath.Join(s.dataDir, entry.Name(), "flat.db")); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// preserveCopy keeps suspect data for diagnosis. The scheduled path calls
// this only with the committed U-1 plan and layout available for a rebuild.
func (s *Shadow) preserveCopy(active bool) error {
	dir := s.path(flatName)
	found, err := exists(dir)
	if err != nil {
		return err
	}
	// Check before locking Pebble. recovering opens the replacement
	// read-only and requires ownership and an absent switch record.
	replacement := false
	if found && !active {
		replacement, err = s.recovering()
		if err != nil {
			return err
		}
	}
	if found {
		lock, err := vfs.Default.Lock(filepath.Join(dir, "LOCK"))
		if err != nil {
			return fmt.Errorf("cannot isolate a locked flat store: %w", err)
		}
		defer lock.Close()
	}
	saved := filepath.Join(s.dataDir, "flat-rejected")
	if active {
		saved = filepath.Join(s.dataDir, "flat-rejected-active")
	}
	err = os.Mkdir(saved, 0700)
	if errors.Is(err, os.ErrExist) {
		// A crash can leave the first rejection half moved. Never depend on
		// that directory being empty, or remove an unowned database.
		owned, ownErr := s.owned()
		if ownErr != nil {
			return ownErr
		}
		used, usedErr := exists(filepath.Join(s.dataDir, usedFile))
		if usedErr != nil {
			return usedErr
		}
		retained, statErr := s.hasRejectedCopy()
		if statErr != nil {
			return statErr
		}
		if retained && owned && !active && (!used || replacement) {
			if err := s.removeOwnedCopy(); err != nil {
				return err
			}
			if err := os.RemoveAll(filepath.Join(s.dataDir, journalDir)); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(s.dataDir, differsFile)); err != nil && !os.IsNotExist(err) {
				return err
			}
			return syncDir(s.dataDir)
		}
		saved, err = os.MkdirTemp(s.dataDir, "flat-rejected-")
	}
	if err != nil {
		return err
	}
	dst := filepath.Join(saved, "flat.db")
	if active {
		dst = s.path(damagedName)
		if err := os.Rename(dst, filepath.Join(saved, "previous.db")); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if found {
		if err := os.Rename(dir, dst); err != nil {
			return err
		}
	} else if active {
		if err := os.Mkdir(dst, 0700); err != nil {
			return err
		}
	}
	for _, name := range []string{differsFile, journalDir, ownedFile} {
		if err := os.Rename(filepath.Join(s.dataDir, name), filepath.Join(saved, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	s.logger.Info("retained unusable flat data", "store", dst, "diagnostics", saved)
	return errors.Join(syncDir(saved), syncDir(s.dataDir))
}

// A damaged database can fail before its switch record can be read. Require
// the retained source and the committed upgrade before moving any files.
func (s *Shadow) recoverUnreadable(active bool, activation *upgrades.Upgrade, checkReplay ReplayCheck) (err error) {
	db, err := OpenFrozen(s.dataDir)
	if err != nil {
		return fmt.Errorf("missing retained IAVL recovery source: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	source, err := openSource(db, s.logger)
	if err != nil {
		return err
	}
	height, err := authorizeActivation(s.dataDir, source, activation)
	if err != nil {
		return err
	}
	if height == 0 && (active || source.last.Version == 0) {
		return errors.New("no verified pre-upgrade state for flat recovery")
	}
	if active && checkReplay != nil {
		if err := checkReplay(height, nil, nil, func() (tmproto.Header, error) {
			return headerAt(db, height-1)
		}); err != nil {
			return err
		}
	}
	return s.preserveCopy(active)
}
