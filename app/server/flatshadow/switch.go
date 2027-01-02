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
	flatstore "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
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
// the unverified header of block first-1 from retained IAVL.
// With a parent and no before, stale carries the retained U-1 hash if available.
type ReplayCheck func(first int64, before, stale []byte, parent func() (tmproto.Header, error)) error

// ConsensusChecks binds local commits to the blocks this node has stored.
type ConsensusChecks struct {
	FirstImport func(int64) (bool, error)
	Tip         ConsensusTip
	Source      func(height int64, hash []byte) error
}

func ChooseActivation(ctx context.Context, dataDir, chainID string, stateSync bool, checks *ConsensusChecks, openApp func() (dbm.DB, error), logger log.Logger, checkReplay ReplayCheck) (bool, error) {
	u, err := upgrades.FlatUpgrade(chainID)
	if err != nil {
		return false, err
	}
	if u == nil {
		// A finished switch still selects the store.
		return newChooser(dataDir, logger).chooseStore(ctx, 0, openApp, nil, nil)
	}
	s := newChooser(dataDir, logger)
	s.scheduled = true
	if checks != nil {
		s.tip, s.checkSource, s.firstImport = checks.Tip, checks.Source, checks.FirstImport
	}
	if join, err := snapshotJoin(dataDir, stateSync, s.tip); join || err != nil {
		if errors.Is(err, ErrCommitMismatch) || noDatabase(err) || s.damagedCopy(err) {
			return false, fmt.Errorf("%w: %s", err, joinAgain)
		}
		return join, err
	}
	return s.chooseStore(ctx, 0, openApp, u, checkReplay)
}

// A new state-sync peer has no IAVL upgrade to execute. Never mistake a
// partial import, a missing disk or an old validator home for a fresh peer.
func snapshotJoin(dir string, enabled bool, tip ConsensusTip) (joined bool, err error) {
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
	return restoredSnapshot(dir, enabled, tip)
}

func restoredSnapshot(dir string, enabled bool, tip ConsensusTip) (joined bool, err error) {
	if openPebble == nil {
		return false, errors.New("state sync needs Pebble")
	}
	db, err := openPebble(flatName, dir, &pebble.Options{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	restored, getErr := db.Get(multi.RestoredKey())
	latest, readErr := latestHeight(db)
	if err := errors.Join(getErr, readErr); err != nil {
		return false, err
	}
	if restored == nil {
		// A manifest cut can erase the restore marker and every flat
		// height. Only an unfinished first sync has no consensus height.
		if enabled && latest == 0 && tip != nil {
			height, _, err := tip(0, nil)
			if err != nil {
				return false, &tipError{err}
			}
			if height != 0 {
				return false, ErrCommitMismatch
			}
		}
		return enabled && latest == 0, nil
	}
	if len(restored) != 8 || binary.BigEndian.Uint64(restored) == 0 || binary.BigEndian.Uint64(restored) > uint64(latest) {
		return false, errors.New("inconsistent verified snapshot height")
	}
	if failed, err := ComparisonMarked(dir); err != nil {
		return false, err
	} else if failed {
		return false, errors.New("snapshot verification failed: " + joinAgain)
	}
	// The snapshot itself was verified before consensus saved its state.
	// Later commits follow the same restart checks as a switched node.
	if tip != nil && uint64(latest) > binary.BigEndian.Uint64(restored) {
		id, err := flatTip(db)
		if err != nil {
			return false, err
		}
		height, _, err := tip(id.Version, id.Hash)
		if err != nil {
			return false, &tipError{err}
		}
		if height != 0 {
			return false, ErrCommitMismatch
		}
	}
	return true, nil
}

type tipError struct{ error }

func (e *tipError) Unwrap() error { return e.error }

// ErrCommitMismatch means the saved result cannot confirm the local commit.
var ErrCommitMismatch = errors.New("cannot verify the latest flat commit")

// A skipped plan can leave a flat store beside the IAVL commit that
// consensus chose. Keep the regular superseded-switch path in that case.
func (s *Shadow) matchesTip(tip int64, hash []byte) (match bool, err error) {
	db, err := OpenFrozen(s.dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	last, readErr := rootmulti.ReadLatestVersion(db)
	if readErr == nil && last != 0 && last < tip {
		return false, nil
	}
	if readErr != nil || last == 0 {
		db = retainedSource{DB: db, height: tip}
	}
	info, err := rootmulti.NewStore(db, s.logger).GetCommitInfo(tip)
	if err != nil {
		return false, err
	}
	return info.Version == tip && len(hash) > 0 && bytes.Equal(info.Hash(), hash), nil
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
	var unmarked bool
	var firstErr error
	recorded, err := s.readSwitch(activation != nil)
	resumeRepair := err == nil && recorded == 0
	if activation != nil {
		used, statErr := exists(filepath.Join(dataDir, usedFile))
		if statErr != nil {
			return false, statErr
		}
		failed, statErr := ComparisonMarked(dataDir)
		if statErr != nil {
			return false, statErr
		}
		// On restart the switch record can be intact while a data block is unreadable.
		if err == nil && recorded != 0 && !failed {
			err = s.checkTables(ctx, true)
		}
		empty := noDatabase(err) && !s.lostCurrent()
		if empty {
			if statErr := requireDir(s.path(flatName)); statErr != nil {
				return false, statErr
			}
			// An unmarked directory can predate the upgrade. Read the
			// committed plan before deciding whether it needs repair.
			if !used && !failed {
				unmarked, empty, err = true, false, nil
				openApp = func() (dbm.DB, error) { return OpenFrozen(dataDir) }
			} else {
				used = true
			}
		}
		if empty || errors.Is(err, flatstore.ErrCorrupt) || errors.Is(err, errMissingActivation) || s.damagedCopy(err) || (used && recorded != 0 && failed) {
			if empty && (checkReplay == nil || s.checkSource == nil) {
				return false, err
			}
			if recoverErr := s.recoverUnreadable(ctx, used, activation, checkReplay); recoverErr != nil {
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
	resumeRepair = resumeRepair && recovering
	if recovering {
		s.logger.Info("checking whether the flat store can be rebuilt",
			"renamed", s.path(damagedName), "action", "keep the renamed directory until replacement is confirmed")
	} else if used, err := OwnsStore(dataDir); err != nil {
		if !errors.Is(err, errMissingStore) || activation == nil || checkReplay == nil || s.checkSource == nil {
			return false, err
		}
		if repairErr := s.recoverUnreadable(ctx, true, activation, checkReplay); repairErr != nil {
			return false, errors.Join(err, repairErr)
		}
		recovering = true
	} else if used && recorded == 0 {
		if activation == nil {
			return false, fmt.Errorf("--%s: this node already runs on %s", SwitchFlag, s.path(flatName))
		}
		// A readable MANIFEST prefix can lose just the switch record.
		// Treat the store as active even if it now looks empty.
		if found, err := exists(s.path("application")); err != nil {
			return false, err
		} else if !found {
			return false, errors.New("missing switch record and retained application.db: " + joinAgain)
		}
		// Even a leftover application.db must not displace a snapshot.
		if joined, err := restoredSnapshot(dataDir, false, s.tip); joined || err != nil {
			return joined, err
		}
		if checkReplay == nil || s.checkSource == nil {
			return false, errors.New("cannot verify the missing switch record without consensus")
		}
		if err := s.recoverUnreadable(ctx, true, activation, checkReplay); err != nil {
			return false, err
		}
		recovering = true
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
				if err == nil && active != nil && tip > id.Version {
					s.logger.Info("flat replay unavailable or inconsistent, checking IAVL", "successor_block", id.Version+1)
				}
			}
		}
		if closeErr := db.Close(); closeErr != nil {
			return false, errors.Join(err, closeErr)
		}
		if err == nil && active != nil && tip != 0 && checkReplay != nil {
			matches, readErr := s.matchesTip(tip, hash)
			if readErr != nil {
				return false, readErr
			}
			if !matches {
				err = fmt.Errorf("%w: flat commit differs from consensus at %d", ErrCommitMismatch, tip)
			}
		}
		if errors.Is(err, ErrCommitMismatch) {
			if checkReplay == nil {
				return false, fmt.Errorf("%w: %s", err, joinAgain)
			}
			if repairErr := s.recoverUnreadable(ctx, true, activation, checkReplay); repairErr != nil {
				return false, errors.Join(err, repairErr)
			}
			active, recorded, recovering, err = nil, 0, true, nil
		}
		if err != nil {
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
		return false, fmt.Errorf("flat cannot replay and application.db is missing, restore a new snapshot: %w", err)
	}
	if err != nil {
		return false, err
	}
	frozen := appDB
	defer func() { err = errors.Join(err, frozen.Close()) }()
	ahead := false
	if activation != nil && recorded > 1 {
		// Before U the import identifies the predecessor. For a rejected
		// active store only the IAVL commit matching consensus can replace it.
		last, readErr := rootmulti.ReadLatestVersion(appDB)
		// The app can commit one block before consensus saves its state.
		// Authenticate the saved height, leaving the extra commit untouched.
		ahead = readErr == nil && tip >= recorded && last == tip+1
		if active != nil && readErr == nil && last != 0 && last != tip && !ahead {
			return false, fmt.Errorf("cannot replay flat at consensus tip %d and IAVL ends at %d, restore a new snapshot", tip, last)
		}
		if readErr != nil || last == 0 || ahead {
			height := recorded - 1
			if active != nil || ahead {
				height = tip
			}
			appDB = retainedSource{DB: appDB, height: height}
		}
	}
	source, err := openSource(appDB, s.logger)
	if err != nil {
		return false, err
	}
	if activation != nil {
		replace := recorded > 0 && tip >= recorded && source.last.Version == tip
		if (active != nil || ahead) && !replace {
			return false, fmt.Errorf("no matching IAVL commit at consensus tip %d, restore a new snapshot", tip)
		}
		if replace && (len(hash) == 0 || !bytes.Equal(hash, source.last.Hash)) {
			return false, fmt.Errorf("IAVL commit at %d differs from consensus", tip)
		}
		height, err = authorizeActivation(dataDir, source, activation, s.checkSource)
		if err != nil {
			return false, err
		}
		if unmarked {
			if height == 0 {
				// Leave a healthy IAVL node and its unrelated directory alone.
				if s.tip != nil && source.last.Version > 0 {
					h, hash, err := s.tip(0, nil)
					if err != nil {
						return false, err
					}
					if h == source.last.Version && bytes.Equal(hash, source.last.Hash) {
						return false, nil
					}
				}
				return false, errors.New("no verified pre-upgrade state for flat recovery")
			}
			if checkReplay == nil || s.checkSource == nil || s.firstImport == nil {
				return false, errors.New("cannot verify the missing switch record without consensus")
			}
			if err := checkPredecessor(checkReplay, height, source.last.Version); err != nil {
				return false, err
			}
			if err := checkRetainedReplay(checkReplay, height, source); err != nil {
				return false, err
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			// Only a confirmed first handoff can defer the comparison.
			var first bool
			first, firstErr = s.checkFirstImport(height)
			if firstErr != nil || !first {
				if err := s.preserveCopy(true); err != nil {
					return false, err
				}
				recovering = true
			}
		}
		// An earlier process isolated the folder. Its marker cannot
		// prove that the replay blocks are still here.
		if resumeRepair && height > 0 && checkReplay != nil {
			if err := checkRetainedReplay(checkReplay, height, source); err != nil {
				return false, err
			}
		}
		_, synthetic := appDB.(retainedSource)
		if replace && synthetic && height == 0 {
			// The extra block can itself schedule the upgrade. A missing
			// height pointer permits only the very next saved commit.
			appDB = frozen
			if !ahead {
				if checkReplay == nil {
					return false, errors.New("cannot verify an interrupted IAVL commit without consensus")
				}
				appDB = retainedSource{DB: frozen, height: tip + 1}
			}
			source, err = openSource(appDB, s.logger)
			if err != nil {
				return false, err
			}
			if source.last.Version != tip+1 {
				return false, fmt.Errorf("expected IAVL commit at %d", tip+1)
			}
			if checkReplay != nil {
				if err := checkReplay(tip+2, source.last.Hash, nil, nil); err != nil {
					return false, err
				}
			}
			height, err = authorizeActivation(dataDir, source, activation, s.checkSource)
			if err != nil {
				return false, err
			}
		}
		if replace && height == 0 {
			// Ordinary startup will reopen IAVL without the height override.
			if _, synthetic := appDB.(retainedSource); synthetic {
				return false, errors.New("cannot resume IAVL without its saved latest height")
			}
			return false, s.retireSuperseded()
		}
		if replace && height == source.last.Version+1 {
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
			if err := checkPredecessor(checkReplay, height, source.last.Version); err != nil {
				return false, err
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
	// Missing local files do not prove a first handoff. The unmarked
	// directory path already checked consensus and set recovering above.
	direct := !recovering
	if direct && !unmarked && s.firstImport != nil {
		direct, firstErr = s.checkFirstImport(height)
		direct = firstErr == nil && direct
	}
	s.logger.Info("switching to the flat store", "height", height)
	err = s.refuseDiffers()
	if err == nil {
		err = s.finish(ctx, source, height, direct)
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
		// Never open leftover tables without their manifest for writing.
		if found && errors.Is(err, flatswitch.ErrNotReady) && !noDatabase(err) && !s.damagedCopy(err) {
			owned, ownErr := s.owned()
			if ownErr != nil {
				return false, ownErr
			}
			if owned {
				var readErr error
				resume, readErr = s.importing(source.last)
				if readErr != nil && !s.damagedCopy(readErr) && !noDatabase(readErr) {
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
		retry := found || s.refuseDiffers() != nil
		if !resume && retry {
			if keepErr := isolate(); keepErr != nil {
				return false, errors.Join(err, keepErr)
			}
		}
		const history = "previously released IAVL heights may be unavailable after repair"
		switch {
		case firstErr != nil:
			s.logger.Error("importing the stopped application", "mode", "unknown", "reason", err, "history", history)
		case !direct:
			s.logger.Error("importing the stopped application again", "reason", err, "history", history)
		case resume:
			s.logger.Info("importing the stopped application", "mode", "resume", "reason", err)
		case retry:
			s.logger.Info("importing the stopped application", "mode", "first", "reason", err)
		default:
			s.logger.Info("importing the stopped application", "mode", "first")
		}
		err = s.rebuild(ctx, appDB, source, direct)
		// A failed marker or read-back belongs to the destination. Retry
		// once from empty, never for a source error or interrupted write.
		if errors.Is(err, live.ErrCopyCorrupt) && ctx.Err() == nil {
			if keepErr := isolate(); keepErr != nil {
				return false, errors.Join(err, keepErr)
			}
			s.logger.Error("replacing damaged partial import", "reason", err)
			err = s.rebuild(ctx, appDB, source, direct)
		}
		if err == nil {
			err = s.finish(ctx, source, height, direct)
		}
		if err != nil {
			if errors.Is(err, errLowDisk) || errors.Is(err, syscall.ENOSPC) {
				return false, fmt.Errorf("free disk space for mandatory upgrade at %d: %w", height, err)
			}
			if live.IsBadNode(err) || errors.Is(err, live.ErrIncomplete) || errors.Is(err, live.ErrSourceDamage) {
				err = fmt.Errorf("%w. If the old database cannot be restored, %s", err, joinAgain)
			}
			return false, fmt.Errorf("mandatory upgrade at %d failed verification after rebuild: %w", height, err)
		}
	}
	atStep("finished")
	return true, nil
}

func (s *Shadow) checkFirstImport(height int64) (bool, error) {
	started := time.Now()
	first, err := s.firstImport(height)
	elapsed := time.Since(started).Microseconds()
	switch {
	case err != nil:
		s.logger.Error("could not confirm first import, comparing before startup", "height", height, "elapsed_us", elapsed, "reason", err)
	case !first:
		s.logger.Info("consensus does not establish a first import, comparing before startup", "height", height, "elapsed_us", elapsed)
	default:
		s.logger.Info("confirmed first import", "height", height, "elapsed_us", elapsed)
	}
	return first, err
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
func (s *Shadow) recorded() (int64, error) { return s.readSwitch(false) }

func (s *Shadow) readSwitch(scheduled bool) (height int64, err error) {
	if ok, err := exists(s.path(flatName)); err != nil || !ok {
		// Never install a copy over a dangling link to another disk.
		if scheduled && err == nil {
			if _, statErr := os.Lstat(s.path(flatName)); !errors.Is(statErr, os.ErrNotExist) {
				return 0, fmt.Errorf("cannot restore over missing disk %s", s.path(flatName))
			}
		}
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
	if noDatabase(err) {
		// Only an owned import is disposable. A scheduled start must
		// authenticate replay for an unmarked directory as well.
		used, usedErr := exists(filepath.Join(s.dataDir, usedFile))
		asked, askedErr := s.replacementAsked()
		lost := s.lostCurrent()
		if usedErr == nil && !used && lost {
			// State sync may have been turned off after creating the
			// first manifest. A never-adopted join has no switch record.
			if fresh, joinErr := interruptedJoin(s.dataDir); joinErr != nil || fresh {
				return 0, joinErr
			}
		}
		if usedErr == nil && askedErr == nil && (!used || asked && !scheduled) && !lost {
			if scheduled && !used {
				if joining, statErr := exists(filepath.Join(s.dataDir, joinFile)); statErr != nil {
					return 0, statErr
				} else if joining {
					return 0, errors.New("cannot import over an interrupted state sync")
				}
				if owned, statErr := s.owned(); statErr != nil {
					return 0, statErr
				} else if !owned {
					return 0, err
				}
			}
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

// A manifest proves Pebble initialized this directory. Scheduled recovery
// also handles empty directories. A real mount point refuses the rename.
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

func noDatabase(err error) bool {
	return err != nil && (errors.Is(err, pebble.ErrDBDoesNotExist) || strings.Contains(err.Error(), "pebble: CURRENT file for DB ") && strings.Contains(err.Error(), " is empty"))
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
	if noDatabase(err) {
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
	if err := s.checkTables(ctx, false); s.damagedCopy(err) || noDatabase(err) {
		return notReady(err)
	} else if err != nil {
		if !s.scheduled {
			return fmt.Errorf("%w. If the disk cannot read the copy, move %s away and the next start imports again",
				err, s.path(flatName))
		}
		return fmt.Errorf("checking %s: %w", s.path(flatName), err)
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
	var db dbm.DB
	if direct {
		db, err = OpenImportDB(flatName, s.dataDir, s.logger)
	} else {
		db, err = s.open(flatName)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var phase string
	var started time.Time
	if _, err := live.Import(ctx, appDB, db, live.Options{Height: info.Version, Direct: direct, Preload: s.preload(appDB, direct), BeforeWrite: func(n int64) error {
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
	if _, err := multi.Adopt(db.(pebbleBacked).DB(), info.Version, info.Timestamp); err != nil {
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

// Keep the switch record in place until the other ownership markers
// have moved durably. An interrupted move repeats the consensus check.
func (s *Shadow) retireSuperseded() error {
	lock, err := vfs.Default.Lock(filepath.Join(s.path(flatName), "LOCK"))
	if err != nil {
		return err
	}
	defer lock.Close()
	saved, err := os.MkdirTemp(s.dataDir, "flat-superseded-")
	if err != nil {
		return err
	}
	for _, name := range []string{usedFile, ownedFile, differsFile, journalDir} {
		if err := os.Rename(filepath.Join(s.dataDir, name), filepath.Join(saved, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := errors.Join(syncDir(saved), syncDir(s.dataDir)); err != nil {
		return err
	}
	if err := os.Rename(s.path(flatName), filepath.Join(saved, flatName+".db")); err != nil {
		return err
	}
	s.logger.Info("retained superseded flat store, continuing on IAVL", "directory", saved)
	return errors.Join(syncDir(saved), syncDir(s.dataDir))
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
	if active {
		return s.preserveCopyAs(true, "retained unusable flat data")
	}
	return s.preserveCopyAs(false, "set aside unused flat files")
}

func (s *Shadow) preserveCopyAs(active bool, message string) error {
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
		// A crash before installation must not forget a lost used marker.
		if used, err := exists(filepath.Join(s.dataDir, usedFile)); err != nil {
			return err
		} else if !used {
			if err := own(s.dataDir); err != nil {
				return err
			}
		}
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
		// Isolate the current directory first. If it is a mount point,
		// leave the previous rejected store and all markers in place.
		if previous, statErr := exists(dst); statErr != nil {
			return statErr
		} else if previous && found {
			staged := filepath.Join(saved, "current.db")
			if err := os.Rename(dir, staged); err != nil {
				_ = os.Remove(saved) // still empty
				return fmt.Errorf("cannot move %s for repair, check whether it is a mount point: %w", dir, err)
			}
			dir = staged
		}
		if err := os.Rename(dst, filepath.Join(saved, "previous.db")); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if found {
		if err := os.Rename(dir, dst); err != nil {
			if errors.Is(err, syscall.EBUSY) {
				_ = os.Remove(saved)
				return fmt.Errorf("cannot move %s for repair, check whether it is a mount point: %w", dir, err)
			}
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
	if found {
		s.logger.Info(message, "store", dst, "diagnostics", saved)
	} else {
		s.logger.Info("retained unusable flat data markers only, store missing", "diagnostics", saved)
	}
	return errors.Join(syncDir(saved), syncDir(s.dataDir))
}

// A replay check can reconcile the predecessor executing U, but no later block.
func checkPredecessor(check ReplayCheck, height, last int64) error {
	if check != nil && height > 0 && last > height {
		return fmt.Errorf("IAVL has advanced past mandatory block %d to %d", height, last)
	}
	return nil
}

// A damaged database can fail before its switch record can be read. Require
// the retained source and the committed upgrade before moving any files.
func (s *Shadow) recoverUnreadable(ctx context.Context, active bool, activation *upgrades.Upgrade, checkReplay ReplayCheck) (err error) {
	db, err := OpenFrozen(s.dataDir)
	if err != nil {
		return fmt.Errorf("missing retained IAVL recovery source: %w: %s", err, joinAgain)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	source, err := openSource(db, s.logger)
	if err != nil {
		return err
	}
	height, err := authorizeActivation(s.dataDir, source, activation, s.checkSource)
	if err != nil {
		return err
	}
	if height == 0 && (active || source.last.Version == 0) {
		return errors.New("no verified pre-upgrade state for flat recovery")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkPredecessor(checkReplay, height, source.last.Version); err != nil {
		return err
	}
	if active && checkReplay != nil {
		if err := checkRetainedReplay(checkReplay, height, source); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Unreadable data may have been active even if the marker is missing.
	return s.preserveCopyAs(active, "retained unusable flat data")
}

// With no block U yet, consensus must bind the retained U-1 directly.
// A predecessor already at U still needs that block.
func checkRetainedReplay(check ReplayCheck, height int64, source stoppedApp) error {
	var root []byte
	if source.last.Version == height-1 {
		root = source.last.Hash
	}
	return check(height, nil, root, func() (tmproto.Header, error) { return headerAt(source.db, height-1) })
}
