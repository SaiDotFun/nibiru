package dbconvert

import (
	"fmt"
	"path/filepath"
	"strings"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/dbdetect"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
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
// at Pebble. Without it, it changes nothing and refuses settings that disagree
// with the files, unless an earlier conversion already exchanged a database.
func BeforeStart(ctx *sdkserver.Context, withBFT bool) error {
	o := Options{Home: ctx.Viper.GetString(flags.FlagHome), Logger: ctx.Logger.With("module", "dbconvert")}
	if withBFT {
		o.BFTDir = ctx.Config.DBDir()
	}
	// Ordinary flat startup opens the frozen database with its own
	// detected engine. Its path need not even be accessible. Explicit
	// conversions still inspect it and preserve their recovery journal.
	flat, _ := flatshadow.OwnsStore(filepath.Join(o.Home, "data"))
	dbs, err := o.databases(flat && !ctx.Viper.GetBool(FlagConvert))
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
		return checkEngines(ctx, dbs)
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

// checkEngines refuses a database that this run would open with another engine
// than the one that wrote it. Databases that the settings leave closed do not
// count.
func checkEngines(ctx *sdkserver.Context, dbs []database) error {
	closed := map[string]bool{
		"evmindexer.db":      !ctx.Viper.GetBool("json-rpc.enable-indexer"),
		"tx_index.db":        ctx.Config.TxIndex.Indexer != "kv",
		"event_search_v1.db": ctx.Config.Storage.DiscardABCIResponses,
	}
	var wrong []string
	for _, db := range dbs {
		if closed[filepath.Base(db.name)] {
			continue
		}
		engine, err := dbdetect.DetectEngine(db.path)
		if err != nil {
			return fmt.Errorf("%s: %w", db.name, err)
		}
		configured, setting := sdkserver.GetAppDBBackend(ctx.Viper), appBackendKey+" in config/app.toml"
		if db.bft {
			configured, setting = dbm.BackendType(ctx.Config.DBBackend), bftBackendKey+" in config/config.toml"
		}
		if configured == "cleveldb" { // cometbft-db may no longer name it
			configured = dbm.GoLevelDBBackend
		}
		if engine != dbdetect.None && string(engine) != string(configured) {
			wrong = append(wrong, fmt.Sprintf("%s holds %s data but the setting is %q: set %s to %q",
				db.name, engine, configured, setting, engine))
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	return fmt.Errorf("the database settings do not match the files, and opening them could lose data:\n  %s\n"+
		"Flags and environment variables override these files. To move every GoLevelDB database to Pebble instead, start with --%s",
		strings.Join(wrong, "\n  "), FlagConvert)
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
