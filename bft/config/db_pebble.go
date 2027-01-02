//go:build pebbledb

package config

import (
	"fmt"
	"os"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

func init() {
	openLoggedPebble = func(name, dir string, logger log.Logger, readOnly bool) (dbm.DB, error) {
		return dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: readOnly, Logger: PebbleLogger{logger}})
	}
}

// PebbleLogger sends Pebble diagnostics to the daemon log.
type PebbleLogger struct{ log.Logger }

func (logger PebbleLogger) Infof(format string, args ...any) {
	logger.Info(fmt.Sprintf(format, args...))
}

func (logger PebbleLogger) Fatalf(format string, args ...any) {
	logger.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
