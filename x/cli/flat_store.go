package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"

	"github.com/NibiruChain/nibiru/v2/app"
)

// flatApp is a NibiruApp whose main store is the flat store it owns.
type flatApp struct {
	*app.NibiruApp
	closeStore func() error
}

func (a flatApp) Close() error {
	return errors.Join(a.NibiruApp.Close(), a.closeStore())
}

// newFlatApp opens data/flat.db as the app's main store. Like the other app
// constructors, it panics when the node cannot start.
func newFlatApp(
	logger log.Logger, db dbm.DB, traceStore io.Writer,
	appOpts servertypes.AppOptions, options []func(*baseapp.BaseApp),
) servertypes.Application {
	store, closeStore, err := openFlatStore(cast.ToString(appOpts.Get(flags.FlagHome)), logger)
	if err != nil {
		panic(fmt.Errorf("open flat store: %w", err))
	}
	// First, because later options configure the store that is set.
	options = append([]func(*baseapp.BaseApp){
		func(b *baseapp.BaseApp) { b.SetCMS(store) },
	}, options...)
	return flatApp{
		NibiruApp:  app.NewNibiruApp(logger, db, traceStore, true, appOpts, options...),
		closeStore: closeStore,
	}
}

// openFlatStore opens the imported flat database of a localnet home. A node
// that switches alone commits a different app hash than its chain, so any
// other chain ID is refused.
func openFlatStore(home string, logger log.Logger) (*multi.Store, func() error, error) {
	genesis, err := cmttypes.GenesisDocFromFile(filepath.Join(home, "config", "genesis.json"))
	if err != nil {
		return nil, nil, err
	}
	if !strings.HasPrefix(genesis.ChainID, "nibiru-localnet-") {
		return nil, nil, fmt.Errorf("chain %q is not a localnet", genesis.ChainID)
	}
	db, err := pebble.Open(filepath.Join(home, "data", "flat.db"),
		&pebble.Options{ErrorIfNotExists: true})
	if err != nil {
		return nil, nil, err
	}
	store := multi.NewStore(db, logger)
	return store, func() error { return errors.Join(store.Close(), db.Close()) }, nil
}
