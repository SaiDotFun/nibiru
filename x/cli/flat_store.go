package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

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
	if err := requireLocalnet(cast.ToString(appOpts.Get(flags.FlagHome))); err != nil {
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

// requireLocalnet refuses every other chain: a node that switches alone
// commits a different app hash than its chain.
func requireLocalnet(home string) error {
	genesis, err := cmttypes.GenesisDocFromFile(filepath.Join(home, "config", "genesis.json"))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(genesis.ChainID, "nibiru-localnet-") {
		return fmt.Errorf("--%s: chain %q is not a localnet", flatshadow.StoreFlag, genesis.ChainID)
	}
	return nil
}
