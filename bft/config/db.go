package config

import (
	"context"
	"fmt"
	"os"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/service"
)

// ServiceProvider takes a config and a logger and returns a ready to go Node.
type ServiceProvider func(context.Context, *Config, log.Logger) (service.Service, error)

// DBContext specifies config information for loading a new DB.
type DBContext struct {
	ID     string
	Config *Config
}

// DBProvider takes a DBContext and returns an instantiated DB.
type DBProvider func(*DBContext) (dbm.DB, error)

// DefaultDBProvider returns a database using the DBBackend and DBDir
// specified in the Config.
func DefaultDBProvider(ctx *DBContext) (dbm.DB, error) {
	dbType := dbm.BackendType(ctx.Config.DBBackend)

	return dbm.NewDB(ctx.ID, dbType, ctx.Config.DBDir())
}

// OpenDBWithLogger keeps database diagnostics in the daemon's log format.
func OpenDBWithLogger(name string, backend dbm.BackendType, dir string, logger log.Logger) (dbm.DB, error) {
	if backend == dbm.PebbleDBBackend && logger != nil {
		opts := &pebble.Options{Logger: pebbleLogger{logger.With("database", name)}}
		return dbm.NewPebbleDBWithOpts(name, dir, opts)
	}
	return dbm.NewDB(name, backend, dir)
}

type pebbleLogger struct{ log.Logger }

func (logger pebbleLogger) Infof(format string, args ...any) {
	logger.Info(fmt.Sprintf(format, args...))
}

func (logger pebbleLogger) Fatalf(format string, args ...any) {
	logger.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
