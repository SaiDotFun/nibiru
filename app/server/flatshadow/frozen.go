//go:build pebbledb

package flatshadow

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
)

// OpenFrozen opens the application.db that the node used before it moved to the
// flat store, for router.NewStore. It is read-only, so nothing can add a block to
// it. The error is os.ErrNotExist if the node no longer has one.
func OpenFrozen(dataDir string) (dbm.DB, error) {
	path := filepath.Join(dataDir, "application.db")
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := dbm.NewPebbleDBWithOpts("application", dataDir,
		&pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return db, nil
}
