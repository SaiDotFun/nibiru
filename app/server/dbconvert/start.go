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
// at Pebble. Otherwise, it uses the engines on disk for this run only,
// unless an earlier conversion already exchanged a database.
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
		return checkEngines(ctx, dbs, withBFT)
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

// checkEngines checks all active directories before changing any settings.
// Each existing database keeps its own engine, even across snapshot restores.
func checkEngines(ctx *sdkserver.Context, dbs []database, withBFT bool) error {
	embedded := withBFT && !ctx.Viper.GetBool("grpc-only")
	closed := map[string]bool{
		"evmindexer":      !embedded || !ctx.Viper.GetBool("json-rpc.enable-indexer"),
		"tx_index":        ctx.Config.TxIndex.Indexer != "kv",
		"event_search_v1": ctx.Config.Storage.DiscardABCIResponses,
	}
	home := ctx.Viper.GetString(flags.FlagHome)
	type detected struct {
		id     string
		engine dbdetect.Engine
		bft    bool
	}
	var active []detected
	for _, db := range dbs {
		id := strings.TrimSuffix(filepath.Base(db.name), ".db")
		// Startup gets its chain ID from genesis. A second blockstore under
		// the default data directory is only relevant to explicit conversion.
		if db.bft && (!embedded || filepath.Dir(filepath.Join(home, db.name)) != filepath.Clean(ctx.Config.DBDir())) {
			continue
		}
		if closed[id] {
			continue
		}
		engine, err := dbdetect.DetectEngine(db.path)
		if err != nil {
			return fmt.Errorf("%s: %w", db.name, err)
		}
		if engine != dbdetect.None {
			active = append(active, detected{id, engine, db.bft})
		}
	}

	// Resolve the consensus default first. The app inherits it when unset.
	for _, db := range active {
		if db.id == "blockstore" && mismatch(ctx.Config.DBBackend, db.engine) {
			warnBackend(ctx, db.id, "config.toml", bftBackendKey, ctx.Config.DBBackend, db.engine)
			ctx.Config.DBBackend = string(db.engine)
			ctx.Viper.Set(bftBackendKey, string(db.engine))
		}
	}
	for _, db := range active {
		if db.bft {
			if mismatch(ctx.Config.DBBackend, db.engine) {
				warnBackend(ctx, db.id, "config.toml", bftBackendKey, ctx.Config.DBBackend, db.engine)
				ctx.Config.SetDBBackend(db.id, string(db.engine))
			}
			continue
		}
		// A frozen application.db has its own reader. Its format must
		// never select the engine for snapshots or the EVM index.
		configured := string(sdkserver.AppDBBackendFor(ctx.Viper, db.id))
		if mismatch(configured, db.engine) {
			warnBackend(ctx, db.id, "app.toml", appBackendKey, configured, db.engine)
			ctx.SetAppDBBackend(db.id, string(db.engine))
		}
	}
	return nil
}

func mismatch(configured string, engine dbdetect.Engine) bool {
	return configured != string(engine) && (configured != "cleveldb" || engine != dbdetect.GoLevelDB)
}

func warnBackend(ctx *sdkserver.Context, id, file, key, configured string, engine dbdetect.Engine) {
	ctx.Logger.Error("WARNING: using database engine from disk for this run only; offline commands still use the setting",
		"database", id, "file", file, "setting", key, "configured", configured, "using", string(engine))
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
