package flatshadow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// SwitchFlag is the first height that runs on the flat store. The node stops
// below it and switches at its next start.
const SwitchFlag = "flat-switch-height"

// atStep is a hook for tests that kill the process between two steps.
var atStep = func(string) {}

// ChooseStore decides which store the node starts on and finishes a switch that
// is due. Call it at every start, before the application opens its database.
// height is the configured switch height or 0. openApp opens application.db.
//
// The record that flatswitch.Finish writes last is what decides. After a crash
// anywhere before it the node belongs to IAVL, and the next call starts over.
func ChooseStore(
	ctx context.Context, dataDir string, height int64,
	openApp func() (dbm.DB, error), logger log.Logger,
) (flat bool, err error) {
	s := &Shadow{dataDir: dataDir, logger: logger.With("module", "flatswitch")}
	if err := os.RemoveAll(s.path(discardedName)); err != nil {
		return false, err
	}
	defer func() {
		if flat && err == nil {
			// A kill during flatswitch.Check leaves it, and no later check runs.
			err = os.RemoveAll(filepath.Join(dataDir, "flat-verify-checkpoint"))
		}
	}()
	recorded, err := s.recorded()
	if err != nil || recorded == 0 && height == 0 {
		return false, err
	}
	if used, err := OwnsStore(dataDir); err != nil {
		return false, err
	} else if used && recorded == 0 {
		return false, fmt.Errorf("--%s: this node already runs on %s", SwitchFlag, s.path(flatName))
	}
	appDB, err := openApp()
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, appDB.Close()) }()
	source, err := openSource(appDB, logger)
	if err != nil {
		return false, err
	}
	side, err := flatswitch.Choose(recorded, height, source.last.Version)
	if err != nil || side != flatswitch.Pending {
		return side == flatswitch.Flat, err
	}

	if err := s.refuseUpgrade(height); err != nil {
		return false, err
	}
	s.logger.Info("switching to the flat store", "height", height)
	if err = s.finish(ctx, source, height); errors.Is(err, flatswitch.ErrNotReady) {
		s.logger.Error("importing the stopped application again", "reason", err.Error())
		if err = s.rebuild(ctx, appDB, source); err == nil {
			err = s.finish(ctx, source, height)
		}
	}
	if err != nil {
		return false, fmt.Errorf("the switch to the flat store did not finish. Nothing is lost: the state is in "+
			"application.db at height %d. Remove the cause and start the node again with the same flags: %w",
			source.last.Version, err)
	}
	atStep("finished")
	return true, nil
}

// refuseUpgrade fails if a chain upgrade is waiting at height. Its changes to the
// set of stores are not tested together with a switch.
func (s *Shadow) refuseUpgrade(height int64) error {
	raw, err := os.ReadFile(filepath.Join(s.dataDir, upgradetypes.UpgradeInfoFilename))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var plan struct {
		Name   string
		Height int64
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		return fmt.Errorf("%s: %w", upgradetypes.UpgradeInfoFilename, err)
	}
	if plan.Height == height {
		return fmt.Errorf("--%s: upgrade %q runs at height %d; choose a later height", SwitchFlag, plan.Name, height)
	}
	return nil
}

// recorded is the height of a finished switch, or 0.
func (s *Shadow) recorded() (height int64, err error) {
	if ok, err := exists(s.path(flatName)); err != nil || !ok {
		return 0, err
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("cannot read from %s whether this node has switched to the flat store; "+
				"move the directory away only if it never has: %w", s.path(flatName), err)
		}
	}()
	db, raw, err := s.openFlat()
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return flatswitch.Recorded(raw)
}

// stoppedApp reads the commits of an IAVL store without loading its trees.
type stoppedApp struct {
	*rootmulti.Store
	last types.CommitID
}

func (a stoppedApp) LastCommitID() types.CommitID { return a.last }

func openSource(db dbm.DB, logger log.Logger) (stoppedApp, error) {
	a := stoppedApp{Store: rootmulti.NewStore(db, logger)}
	height := rootmulti.GetLatestVersion(db)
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

func (s *Shadow) finish(ctx context.Context, source stoppedApp, height int64) (err error) {
	if err := s.claim(); err != nil {
		return err
	}
	if ok, err := exists(s.path(flatName)); err != nil {
		return err
	} else if !ok {
		return notReady(errors.New("there is no copy"))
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
	return flatswitch.Finish(ctx, flatswitch.Copy{
		DB: raw, Store: store, Journal: j, Keys: s.keys,
		Imported: types.CommitID{Version: imported.Height, Hash: imported.AppHash},
	}, source, height)
}

// rebuild replaces the copy by an import of the stopped application. An import
// of the same height that a crash interrupted continues.
func (s *Shadow) rebuild(ctx context.Context, appDB dbm.DB, source stoppedApp) (err error) {
	resume, err := s.importing(source.last.Version)
	if err != nil {
		return err
	}
	if err := s.checkFree(freeToImport); err != nil && !resume {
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
	if _, err := live.Import(ctx, appDB, db, live.Options{Height: info.Version, Progress: func(p live.Progress) {
		atStep("import " + p.Phase)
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

// importing reports whether the copy is an unadopted import of height.
func (s *Shadow) importing(height int64) (resume bool, err error) {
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
	return info.Unmarshal(raw) == nil && info.Version == height, nil
}

// AttachGate keeps app from running the switch height on IAVL and calls stop
// when the block before it has committed. stop must not wait for the app.
func AttachGate(app any, height int64, stop func()) error {
	a, ok := app.(App)
	if !ok {
		return fmt.Errorf("--%s: unsupported application %T", SwitchFlag, app)
	}
	flatswitch.AttachGate(a.GetBaseApp(), height, stop)
	return nil
}
