//go:build pebbledb

package config

import (
	"fmt"
	"os"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

func init() {
	openLoggedPebble = func(name, dir string, logger log.Logger) (dbm.DB, error) {
		return dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{Logger: pebbleLogger{logger}})
	}
}

type pebbleLogger struct{ log.Logger }

func (logger pebbleLogger) Infof(format string, args ...any) {
	logger.Info(fmt.Sprintf(format, args...))
}

func (logger pebbleLogger) Fatalf(format string, args ...any) {
	logger.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
