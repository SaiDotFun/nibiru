package dbconvert

import (
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/dbdetect"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// FlagConvert turns on conversion at startup.
const FlagConvert = "db-convert"

const (
	bftBackendKey = "db_backend"
	appBackendKey = "app-db-backend"
)

// BeforeStart runs before the node opens any database. With --db-convert it
// converts GoLevelDB databases and points this run and the configuration files
// at Pebble. Without it, it only logs settings that disagree with the files,
// unless an earlier conversion already exchanged a database.
func BeforeStart(ctx *sdkserver.Context, withBFT bool) error {
	o := Options{Home: ctx.Viper.GetString(flags.FlagHome), Logger: ctx.Logger.With("module", "dbconvert")}
	if withBFT {
		o.BFTDir = ctx.Config.DBDir()
	}
	dbs, err := o.databases()
	if err != nil {
		return err
	}
	st, _, err := loadState(o.Home)
	if err != nil {
		return err
	}
	unfinished, err := installing(dbs, st)
	if err != nil {
		return err
	}
	if !ctx.Viper.GetBool(FlagConvert) && !unfinished {
		logMismatches(ctx, o, dbs)
		return nil
	}
	if err := Run(o); err != nil {
		return err
	}
	usePebble(ctx, o)
	return nil
}

// usePebble overrides flags and environment for this run and updates the
// files for later ones. The databases decide the engine, so a configuration
// that cannot be written, such as a read-only mount, does not stop the node.
func usePebble(ctx *sdkserver.Context, o Options) {
	configDir := filepath.Join(o.Home, "config")
	set := func(file, key string) {
		ctx.Viper.Set(key, string(dbm.PebbleDBBackend))
		path := filepath.Join(configDir, file)
		if err := setTopLevelString(path, key, string(dbm.PebbleDBBackend)); err != nil {
			o.Logger.Error("set this to pebbledb by hand; the databases now use Pebble",
				"file", path, "setting", key, "error", err.Error())
		}
	}
	set("app.toml", appBackendKey)
	if o.BFTDir != "" {
		set("config.toml", bftBackendKey)
		ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	}
}

func logMismatches(ctx *sdkserver.Context, o Options, dbs []database) {
	for _, db := range dbs {
		engine, err := dbdetect.DetectEngine(db.path)
		if err != nil {
			o.Logger.Error("cannot identify a database", "database", db.name, "error", err.Error())
			continue
		}
		configured := sdkserver.GetAppDBBackend(ctx.Viper)
		if db.bft {
			configured = dbm.BackendType(ctx.Config.DBBackend)
		}
		if configured == dbm.CLevelDBBackend {
			configured = dbm.GoLevelDBBackend
		}
		if engine != dbdetect.None && string(engine) != string(configured) {
			o.Logger.Error("the configured database engine does not match the files",
				"database", db.name, "configured", configured, "found", engine)
		}
	}
}

// Command converts a stopped node's databases without starting it, so that a
// large archive can be prepared before its next restart.
func Command() *cobra.Command {
	return &cobra.Command{
		Use:   "convert-db",
		Short: "Convert a stopped node's GoLevelDB databases to Pebble",
		Long: `Convert a stopped node's GoLevelDB databases to Pebble.

Each database is copied, compared with its source record by record, and then
exchanged. The command can be interrupted and run again. The originals are kept
beside the new directories with the suffix ` + originalSuffix + ` until the node
has run on Pebble, stopped cleanly, and started once more.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := sdkserver.GetServerContextFromCmd(cmd)
			o := Options{
				Home: ctx.Config.RootDir, BFTDir: ctx.Config.DBDir(),
				Logger: ctx.Logger.With("module", "dbconvert"),
			}
			if err := Run(o); err != nil {
				return err
			}
			usePebble(ctx, o)
			return nil
		},
	}
}
