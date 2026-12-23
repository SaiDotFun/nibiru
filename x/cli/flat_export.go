package main

import (
	"fmt"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// exportStore is a flat store that can present any retained height as its
// latest one. The store's own LoadVersion undoes every later block in memory
// and refuses backfilled heights, because their commit info has IAVL hashes.
type exportStore struct {
	*multi.Store
	past storetypes.CacheMultiStore // nil at the latest height
	id   storetypes.CommitID        // of past
}

// LoadVersion loads the latest height, which checks the database, and then
// reads version from history.
func (s *exportStore) LoadVersion(version int64) error {
	if err := s.LoadLatestVersion(); err != nil {
		return err
	}
	past, err := s.CacheMultiStoreWithVersion(version)
	if err != nil {
		return err
	}
	// The app must have the stores of that height, as IAVL also requires.
	if err := s.CheckStoreLayout(version); err != nil {
		return err
	}
	info, err := s.GetCommitInfo(version)
	if err != nil {
		return err
	}
	s.past, s.id = past, info.CommitID()
	return nil
}

func (s *exportStore) CacheMultiStore() storetypes.CacheMultiStore {
	if s.past != nil {
		return s.past
	}
	return s.Store.CacheMultiStore()
}

func (s *exportStore) LastCommitID() storetypes.CommitID {
	if s.past != nil {
		return s.id
	}
	return s.Store.LastCommitID()
}

// exportOptions returns the options that make the export app read db, and the
// function that closes its store. On IAVL there are none.
func exportOptions(
	db dbm.DB, logger log.Logger, appOpts servertypes.AppOptions,
) (options []func(*baseapp.BaseApp), closeStore func() error, err error) {
	if !cast.ToBool(appOpts.Get(flatshadow.StoreFlag)) {
		return nil, func() error { return nil }, nil
	}
	backed, ok := db.(interface{ DB() *pebble.DB })
	if !ok {
		return nil, nil, fmt.Errorf("the flat store needs Pebble, not %T", db)
	}
	store := &exportStore{Store: multi.NewStore(backed.DB(), logger)}
	option := func(app *baseapp.BaseApp) { app.SetCMS(store) }
	return []func(*baseapp.BaseApp){option}, store.Close, nil
}
