// flat-shadow replays a node's committed blocks through two Nibiru apps, one on
// IAVL and one on the flat store, and reports the first difference in results,
// events, gas or state. See README.md.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type config struct {
	blocks, iavl, shadow, backend string
	to, scanEvery, flatFrom       int64
	control                       bool
}

func main() {
	var c config
	flag.StringVar(&c.blocks, "blocks", "", "node home with blockstore.db, state.db and config/genesis.json")
	flag.StringVar(&c.iavl, "iavl", "", "home of the IAVL app; starts from genesis without a data/application.db")
	flag.StringVar(&c.shadow, "shadow", "", "home of the second app; starts from genesis when it holds no state")
	flag.StringVar(&c.backend, "backend", "pebbledb", "database engine of the block, state and IAVL databases")
	flag.Int64Var(&c.to, "to", 0, "last height to replay; 0 means the recorded tip")
	flag.Int64Var(&c.scanEvery, "scan-every", 0, "also compare the whole state every N blocks")
	flag.Int64Var(&c.flatFrom, "flat-from", 0, "first height the chain committed on the flat store; from there the second app must match its app hashes")
	flag.BoolVar(&c.control, "control", false, "run the second app on IAVL too, to rule out differences the store did not cause")
	flag.Parse()
	if c.blocks == "" || c.iavl == "" || c.shadow == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(c config) (err error) {
	logger := log.NewTMLogger(log.NewSyncWriter(os.Stderr))
	var closers []func() error
	defer func() {
		for i := len(closers) - 1; i >= 0; i-- {
			err = errors.Join(err, closers[i]())
		}
	}()
	open := func(home, name string) (dbm.DB, error) {
		db, err := dbm.NewDB(name, dbm.BackendType(c.backend), filepath.Join(home, "data"))
		if err == nil {
			closers = append(closers, db.Close)
		}
		return db, err
	}

	blockDB, err := open(c.blocks, "blockstore")
	if err != nil {
		return err
	}
	stateDB, err := open(c.blocks, "state")
	if err != nil {
		return err
	}
	chain := Chain{Blocks: store.NewBlockStore(blockDB), States: sm.NewStore(stateDB, sm.StoreOptions{})}
	if chain.Tip, err = chain.States.Load(); err != nil {
		return err
	}
	if chain.Tip.IsEmpty() {
		return fmt.Errorf("%s has no recorded chain state", c.blocks)
	}

	newSide := func(name, home string, options ...func(*baseapp.BaseApp)) (*Side, error) {
		db, err := open(home, "application")
		if err != nil {
			return nil, err
		}
		return openSide(name, home, chain.Tip.ChainID, db, options...), nil
	}
	iavl, err := newSide("iavl", c.iavl)
	if err != nil {
		return err
	}
	var shadow *Side
	if c.control {
		shadow, err = newSide("control", c.shadow)
	} else {
		var flat storetypes.CommitMultiStore
		var closeFlat func() error
		if flat, closeFlat, err = openFlat(c.shadow, logger); err == nil {
			closers = append(closers, closeFlat)
			shadow = openSide("flat", c.shadow, chain.Tip.ChainID, dbm.NewMemDB(),
				func(b *baseapp.BaseApp) { b.SetCMS(flat) })
		}
	}
	if err != nil {
		return err
	}

	for _, side := range []*Side{iavl, shadow} {
		if side.App.LastBlockHeight() > 0 {
			continue
		}
		genesis, err := cmttypes.GenesisDocFromFile(filepath.Join(c.blocks, "config", "genesis.json"))
		if err != nil {
			return err
		}
		if _, err := InitChain(side, genesis); err != nil {
			return err
		}
	}

	to := c.to
	if to == 0 {
		to = chain.Tip.LastBlockHeight
	}
	err = Replay{
		Chain: chain, IAVL: iavl, Shadow: shadow,
		SameHash: c.control, FlatFrom: c.flatFrom, ScanEvery: c.scanEvery, Logger: logger,
	}.Run(to)
	if err != nil {
		return err
	}
	fmt.Printf("no difference through height %d; %s %s, %s %s\n",
		to, iavl.Name, iavl.Spent, shadow.Name, shadow.Spent)
	return nil
}

// appOptions sets only the home directory. Every other option keeps its
// default, because node settings must not change block execution.
type appOptions string

func (home appOptions) Get(name string) any {
	if name == flags.FlagHome {
		return string(home)
	}
	return nil
}

func openSide(
	name, home, chainID string, db dbm.DB, options ...func(*baseapp.BaseApp),
) *Side {
	options = append(options, baseapp.SetChainID(chainID))
	return NewSide(name, app.NewNibiruApp(
		log.NewNopLogger(), db, nil, true, appOptions(home), options...))
}
