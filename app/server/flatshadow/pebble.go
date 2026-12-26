//go:build pebbledb

package flatshadow

import (
	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

func init() {
	activeLogger = func(logger log.Logger, name string) pebble.Logger {
		return cmtcfg.PebbleLogger{Logger: logger.With("database", name)}
	}
	openPebble = func(name, dir string, opts *pebble.Options) (dbm.DB, error) {
		return dbm.NewPebbleDBWithOpts(name, dir, opts)
	}
}
