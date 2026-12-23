package main

import (
	"errors"
	"path/filepath"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// openFlat opens or creates the flat store in a node home.
func openFlat(home string, logger log.Logger) (storetypes.CommitMultiStore, func() error, error) {
	db, err := pebble.Open(filepath.Join(home, "data", "flat.db"), &pebble.Options{})
	if err != nil {
		return nil, nil, err
	}
	store := multi.NewStore(db, logger)
	return store, func() error { return errors.Join(store.Close(), db.Close()) }, nil
}
