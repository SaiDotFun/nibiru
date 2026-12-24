package config

import (
	"context"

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

// OpenDBWithLogger opens a database for the daemon. It keeps diagnostics in the
// daemon's log format, and a GoLevelDB that fails to write ends the process.
func OpenDBWithLogger(name string, backend dbm.BackendType, dir string, logger log.Logger) (dbm.DB, error) {
	if backend == dbm.PebbleDBBackend && openLoggedPebble != nil && logger != nil {
		return openLoggedPebble(name, dir, logger.With("database", name))
	}
	db, err := dbm.NewDB(name, backend, dir)
	if err == nil && backend == dbm.GoLevelDBBackend && logger != nil {
		return newGoLevelDB(db, logger.With("database", name)), nil
	}
	return db, err
}

var openLoggedPebble func(name, dir string, logger log.Logger) (dbm.DB, error)
