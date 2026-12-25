package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb/opt"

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

	return OpenDBWithLogger(ctx.ID, dbType, ctx.Config.DBDir(), nil)
}

// LockBlockStoreDir serializes startup with offline status. Both engines
// reject a writer immediately while a read-only process holds the database.
// Close the directory to release the lock.
func LockBlockStoreDir(dir string, wait bool) (*os.File, error) {
	f, err := os.Open(filepath.Join(dir, "blockstore.db"))
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_EX
	if !wait {
		mode |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// OpenDBWithLogger keeps database diagnostics in the daemon's log format.
func OpenDBWithLogger(name string, backend dbm.BackendType, dir string, logger log.Logger) (dbm.DB, error) {
	if name == "blockstore" && (backend == dbm.GoLevelDBBackend || backend == dbm.PebbleDBBackend) {
		if err := os.MkdirAll(filepath.Join(dir, "blockstore.db"), 0755); err != nil {
			return nil, err
		}
		lock, err := LockBlockStoreDir(dir, true)
		if err != nil {
			return nil, err
		}
		defer lock.Close()
	}
	if backend == dbm.PebbleDBBackend && openLoggedPebble != nil && logger != nil {
		return openLoggedPebble(name, dir, logger.With("database", name), false)
	}
	return dbm.NewDB(name, backend, dir)
}

// OpenDBReadOnly opens an existing consensus database without logging WAL replay.
func OpenDBReadOnly(name string, cfg *Config) (dbm.DB, error) {
	switch dbm.BackendType(cfg.DBBackend) {
	case dbm.GoLevelDBBackend:
		return dbm.NewGoLevelDBWithOpts(name, cfg.DBDir(), &opt.Options{ReadOnly: true})
	case dbm.PebbleDBBackend:
		if openLoggedPebble != nil {
			return openLoggedPebble(name, cfg.DBDir(), log.NewNopLogger(), true)
		}
	}
	return nil, fmt.Errorf("unsupported read-only database backend %q", cfg.DBBackend)
}

var openLoggedPebble func(name, dir string, logger log.Logger, readOnly bool) (dbm.DB, error)
