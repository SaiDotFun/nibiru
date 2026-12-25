package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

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

// SetDBBackend records the engine used by an existing consensus database.
func (cfg *Config) SetDBBackend(name, engine string) {
	if cfg.dbBackends == nil {
		cfg.dbBackends = make(map[string]string)
	}
	cfg.dbBackends[name] = engine
}

// BackendFor returns the configured default for new databases.
func (cfg *Config) BackendFor(name string) dbm.BackendType {
	if engine := cfg.dbBackends[name]; engine != "" {
		return dbm.BackendType(engine)
	}
	return dbm.BackendType(cfg.DBBackend)
}

// DefaultDBProvider returns a database using the DBBackend and DBDir
// specified in the Config.
func DefaultDBProvider(ctx *DBContext) (dbm.DB, error) {
	dbType := ctx.Config.BackendFor(ctx.ID)

	return OpenDBWithLogger(ctx.ID, dbType, ctx.Config.DBDir(), nil)
}

// OpenDBWithLogger keeps database diagnostics in the daemon's log format.
func OpenDBWithLogger(name string, backend dbm.BackendType, dir string, logger log.Logger) (dbm.DB, error) {
	open := func() (dbm.DB, error) {
		if backend == dbm.PebbleDBBackend && openLoggedPebble != nil && logger != nil {
			return openLoggedPebble(name, dir, logger.With("database", name), false)
		}
		return dbm.NewDB(name, backend, dir)
	}
	db, first := open()
	if name != "blockstore" || !errors.Is(first, syscall.EAGAIN) {
		return db, first
	}
	// Cosmovisor may be reading the saved height while RPC starts.
	if logger != nil {
		logger.Info("retrying block store open", "error", first)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
		if db, err := open(); !errors.Is(err, syscall.EAGAIN) {
			return db, err
		}
	}
	return nil, first
}

// OpenDBReadOnly opens an existing consensus database without logging WAL replay.
func OpenDBReadOnly(name string, cfg *Config) (dbm.DB, error) {
	// Both engines can create LOCK even for read-only opens.
	info, err := os.Lstat(filepath.Join(cfg.DBDir(), name+".db", "LOCK"))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid %s database lock file", name)
	}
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
