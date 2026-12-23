package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// exportStore is a flat store that can present any height that the node still
// has as its latest one. The store's own LoadVersion undoes every later block in
// memory and refuses backfilled heights, because their commit info has IAVL
// hashes. Heights before the flat history come from the old application.db.
type exportStore struct {
	*multi.Store
	db      *pebble.DB
	dataDir string
	logger  log.Logger

	frozen dbm.DB                     // application.db, nil unless past needs it
	past   storetypes.CacheMultiStore // nil at the latest height
	id     storetypes.CommitID        // of past
}

// LoadVersion loads the latest height, which checks the database, and then
// reads version from history.
func (s *exportStore) LoadVersion(version int64) error {
	if err := s.LoadLatestVersion(); err != nil {
		return err
	}
	past, err := s.CacheMultiStoreWithVersion(version)
	if errors.Is(err, flat.ErrPruned) {
		return s.loadFrozen(version, err)
	}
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

// loadFrozen reads version through the router, which decides if the old
// application.db has it. Without that database the answer is refused.
func (s *exportStore) loadFrozen(version int64, refused error) (err error) {
	s.frozen, err = flatshadow.OpenFrozen(s.dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return refused
	}
	if err != nil {
		return errors.Join(refused, err)
	}
	routed, err := router.NewStore(s.Store, s.db, s.frozen, s.logger)
	if err != nil {
		return errors.Join(refused, err)
	}
	info, err := routed.GetCommitInfo(version)
	if err != nil {
		return err
	}
	had := map[string]bool{}
	for _, store := range info.StoreInfos {
		had[store.Name] = true
	}
	for name, key := range s.StoreKeysByName() {
		if s.GetCommitKVStore(key).GetStoreType() == storetypes.StoreTypeIAVL && !had[name] {
			return fmt.Errorf("store %q did not exist at height %d; use the binary of that height", name, version)
		}
	}
	past, err := routed.CacheMultiStoreWithVersion(version)
	if err != nil {
		return fmt.Errorf("application.db at height %d: %w", version, err)
	}
	s.past, s.id = past, info.CommitID()
	return nil
}

// Close closes the store and application.db. The caller closes the flat database.
func (s *exportStore) Close() error {
	err := s.Store.Close()
	if s.frozen != nil {
		err = errors.Join(err, s.frozen.Close())
	}
	return err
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
	store := &exportStore{
		Store: multi.NewStore(backed.DB(), logger), db: backed.DB(), logger: logger,
		dataDir: filepath.Join(cast.ToString(appOpts.Get(flags.FlagHome)), "data"),
	}
	option := func(app *baseapp.BaseApp) { app.SetCMS(store) }
	return []func(*baseapp.BaseApp){option}, store.Close, nil
}
