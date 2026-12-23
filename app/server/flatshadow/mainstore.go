package flatshadow

import (
	"errors"
	"fmt"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
)

// StoreFlag runs the application on the flat store instead of IAVL. It changes
// the app hash, so every validator has to switch at the same height.
const StoreFlag = "flat-store"

// OpenStore opens the flat database as the application's own. It must hold an
// adopted import, because an empty one would start a new chain, unless stateSync
// says that a snapshot will fill it.
func OpenStore(dataDir string, stateSync bool, logger log.Logger) (dbm.DB, error) {
	s := &Shadow{dataDir: dataDir, logger: logger}
	height, err := s.copiedHeight()
	if err != nil {
		return nil, err
	}
	if height == 0 && !stateSync {
		return nil, fmt.Errorf("--%s: %s has no adopted state; import it first", StoreFlag, s.path(flatName))
	}
	db, _, err := s.openFlat()
	return db, err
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
