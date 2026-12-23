package flatshadow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
)

// StoreFlag runs the application on the flat store instead of IAVL. It changes
// the app hash, so every validator has to switch at the same height.
const StoreFlag = "flat-store"

// usedFile exists once a node has opened the flat database as its state.
const usedFile = "flat-store.used"

// OpenStore opens the flat database as the application's own. It must hold an
// adopted import, because an empty one would start a new chain. Only a node
// that joins by state sync may start empty; if it already has blocks, the
// handshake with consensus fails.
func OpenStore(dataDir string, stateSync bool, logger log.Logger) (dbm.DB, error) {
	s := &Shadow{dataDir: dataDir, logger: logger}
	if _, err := os.Stat(s.path(flatName)); err != nil && !(stateSync && errors.Is(err, os.ErrNotExist)) {
		return nil, fmt.Errorf("--%s: no imported state: %w", StoreFlag, err)
	}
	db, raw, err := s.openFlat()
	if err != nil {
		return nil, err
	}
	if err := s.checkStore(db, raw, stateSync); err != nil {
		return nil, errors.Join(fmt.Errorf("--%s: %s: %w", StoreFlag, s.path(flatName), err), db.Close())
	}
	if err := own(dataDir); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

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
	return syncDir(dataDir)
}

// RequireLocalnet refuses flag unless the genesis file is a localnet's. It is
// the one rule for running on the flat store and for switching to it: a node
// that could switch where it cannot start on flat would never start again.
func RequireLocalnet(flag, genesisFile string) error {
	genesis, err := cmttypes.GenesisDocFromFile(genesisFile)
	if err != nil {
		return fmt.Errorf("--%s: read chain ID from genesis: %w", flag, err)
	}
	if !strings.HasPrefix(genesis.ChainID, "nibiru-localnet-") {
		return fmt.Errorf("--%s cannot be used on %s: it is not a localnet", flag, genesis.ChainID)
	}
	return nil
}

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
		return false, fmt.Errorf("%s says that this node's state is in %s, which is missing: "+
			"restore or mount it, and delete the first file only to give that state up", marker, s.path(flatName))
	}
	if used || !found {
		return used, nil
	}
	recorded, err := s.recorded()
	return recorded != 0, err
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

// StoreOption makes a BaseApp use the flat store on a database from OpenStore.
// Pass it to NewNibiruApp before the options that configure the store.
func StoreOption(db dbm.DB, logger log.Logger) (func(*baseapp.BaseApp), error) {
	backed, ok := db.(pebbleBacked)
	if !ok {
		return nil, fmt.Errorf("--%s needs Pebble, not %T", StoreFlag, db)
	}
	return func(app *baseapp.BaseApp) { app.SetCMS(multi.NewStore(backed.DB(), logger)) }, nil
}

// CloseStore returns the function that closes app's flat store, to call before
// its database closes. It fails if the app does not use one.
func CloseStore(app any) (func() error, error) {
	if a, ok := app.(App); ok {
		if store, ok := a.GetBaseApp().CommitMultiStore().(*multi.Store); ok {
			return store.Close, nil
		}
	}
	return nil, errors.New("--" + StoreFlag + ": the application did not select the flat store")
}
