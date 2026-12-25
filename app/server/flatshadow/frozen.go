//go:build pebbledb

package flatshadow

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/NibiruChain/nibiru/v2/app/server/dbdetect"
)

// OpenFrozen opens the application.db that the node used before it moved to the
// flat store, for router.NewStore. It is read-only, so nothing can add a block to
// it. The error is os.ErrNotExist if the node no longer has one.
func OpenFrozen(dataDir string) (dbm.DB, error) { return openOld(dataDir, true) }

// openOld also opens it for the cleanup, which only deletes.
func openOld(dataDir string, readOnly bool) (dbm.DB, error) {
	path := filepath.Join(dataDir, "application.db")
	engine, err := dbdetect.DetectEngine(path)
	if err != nil {
		return nil, err
	}
	var db dbm.DB
	switch engine {
	case dbdetect.None:
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w in %s", dbdetect.ErrUnrecognized, path)
	case dbdetect.GoLevelDB:
		db, err = dbm.NewGoLevelDBWithOpts("application", dataDir,
			&opt.Options{ReadOnly: readOnly, ErrorIfMissing: true})
	case dbdetect.PebbleDB:
		db, err = dbm.NewPebbleDBWithOpts("application", dataDir,
			&pebble.Options{ReadOnly: readOnly, ErrorIfNotExists: true})
	default:
		return nil, fmt.Errorf("open %s: unsupported engine %q", path, engine)
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return db, nil
}
