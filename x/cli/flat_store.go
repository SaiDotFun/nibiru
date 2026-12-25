package main

import (
	"io"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
)

// newFlatApp builds the app on the flat store in db, which the start command
// opened with flatshadow.OpenStore and whose store it closes. Like the other
// app constructors, it panics when the node cannot start.
func newFlatApp(
	logger log.Logger, db dbm.DB, traceStore io.Writer,
	appOpts servertypes.AppOptions, options []func(*baseapp.BaseApp),
) servertypes.Application {
	genesis := filepath.Join(cast.ToString(appOpts.Get(flags.FlagHome)), "config", "genesis.json")
	if err := flatshadow.RequireLocalnet(flatshadow.StoreFlag, genesis); err != nil {
		panic(err)
	}
	flatStore, err := flatshadow.StoreOption(db, logger)
	if err != nil {
		panic(err)
	}
	// First, because later options configure the store that is set.
	options = append([]func(*baseapp.BaseApp){flatStore}, options...)
	return app.NewNibiruApp(logger, db, traceStore, true, appOpts, options...)
}
