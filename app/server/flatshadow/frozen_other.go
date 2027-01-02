//go:build !pebbledb

package flatshadow

import (
	"errors"

	dbm "github.com/cometbft/cometbft-db"
)

// OpenFrozen needs Pebble, as the flat store does.
func OpenFrozen(dataDir string) (dbm.DB, error) { return openOld(dataDir, true) }

func openOld(string, bool) (dbm.DB, error) {
	return nil, errors.New("this binary was built without the pebbledb tag")
}
