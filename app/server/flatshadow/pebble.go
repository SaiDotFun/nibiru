//go:build pebbledb

package flatshadow

import (
	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
)

func init() {
	openPebble = func(name, dir string, opts *pebble.Options) (dbm.DB, error) {
		return dbm.NewPebbleDBWithOpts(name, dir, opts)
	}
}
