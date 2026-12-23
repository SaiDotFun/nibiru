package flatshadow

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/NibiruChain/nibiru/v2/app/server/dbdetect"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/oldheights"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
)

// OldDataCommand says whether a node on the flat store still needs its old
// application.db. It never removes anything.
func OldDataCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check-old-app-db",
		Short: "Say whether a node on the flat store still needs its old application.db",
		Long: `Say whether a node on the flat store still needs its old application.db.

Stop the node first. If it starts with pruning flags or --min-retain-blocks,
pass the same ones here. The answer is one of:

  NEEDED                  only application.db has some heights that the pruning
                          settings keep, or a new flat.db is being made from it
  NEEDED FOR PROOFS ONLY  flat.db has the state of every height that is kept, but
                          no IAVL proofs for some of them
  NOT NEEDED FOR QUERIES  the settings keep none of its heights, but with the
                          blocks since the switch it can replace a damaged flat.db
  FREE TO REMOVE          none of these

A node with min-retain-blocks = 0 keeps all blocks and never gets the last
answer. Its operator decides whether a replacement for flat.db is worth the disk
space. Without application.db it takes a state sync or a copy from another node.

The command also names the heights that nobody can read after the removal, by
query or by export. A node that is set to answer old heights from application.db
does not start without it.

This command only reads. Removing application.db is up to the operator.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := sdkserver.GetServerContextFromCmd(cmd)
			return checkOldData(cmd.OutOrStdout(), ctx)
		},
	}
	cmd.Flags().String(sdkserver.FlagPruning, pruningtypes.PruningOptionDefault, "Pruning strategy of the node (default|nothing|everything|custom)")
	cmd.Flags().Uint64(sdkserver.FlagPruningKeepRecent, 0, "Number of recent heights that the node keeps (ignored if pruning is not 'custom')")
	cmd.Flags().Uint64(sdkserver.FlagPruningInterval, 0, "Height interval at which the node prunes (ignored if pruning is not 'custom')")
	cmd.Flags().Uint64(sdkserver.FlagMinRetainBlocks, 0, "Number of recent blocks that the node keeps, or 0 for all")
	return cmd
}

func checkOldData(out io.Writer, ctx *sdkserver.Context) error {
	opts, err := sdkserver.GetPruningOptionsFromFlags(ctx.Viper)
	if err != nil {
		return err
	}
	dataDir := filepath.Join(ctx.Viper.GetString(flags.FlagHome), "data")
	path := filepath.Join(dataDir, "application.db")
	if rebuilding, err := beingRebuilt(dataDir); err != nil {
		return err
	} else if rebuilding {
		_, err = fmt.Fprintf(out, "NEEDED: %s is the source for a new flat.db, which is not finished\n", path)
		return err
	}
	report, size, err := oldData(dataDir, opts)
	if errors.Is(err, oldheights.ErrEmpty) {
		_, err = fmt.Fprintf(out, "%s holds no heights: nothing to remove\n", path)
		return err
	} else if err != nil {
		return err
	}
	base, err := oldestBlock(ctx.Config.DBDir(), dbm.BackendType(ctx.Config.DBBackend))
	if err != nil {
		return fmt.Errorf("find the oldest block: %w", err)
	}
	// The blocks since the switch, on top of the old state, make flat.db again.
	rebuild := base <= report.LastIAVL+1

	kept := fmt.Sprintf("the last %d heights", opts.KeepRecent)
	if opts.Strategy == pruningtypes.PruningNothing {
		kept = "every height"
	}
	lines := []string{
		fmt.Sprintf("%s: %.1f MiB, ends at height %d", path, float64(size)/(1<<20), report.LastIAVL),
		fmt.Sprintf("flat.db: heights %d to %d", report.OldestFlat, report.Tip),
		fmt.Sprintf("blocks: from height %d", base),
		"pruning keeps " + kept,
	}
	switch {
	case !report.Needed.Empty():
		lines = append(lines, fmt.Sprintf("NEEDED: only application.db has heights %d to %d",
			report.Needed.First, report.Needed.Last))
	case !report.ProofsOnly.Empty():
		lines = append(lines, fmt.Sprintf("NEEDED FOR PROOFS ONLY: flat.db has the state of every height that is kept, "+
			"but no IAVL proofs for heights %d to %d", report.ProofsOnly.First, report.ProofsOnly.Last))
	case rebuild:
		lines = append(lines, "NOT NEEDED FOR QUERIES: the settings keep no height of it")
		if ctx.Viper.GetUint64(sdkserver.FlagMinRetainBlocks) == 0 {
			lines = append(lines, "min-retain-blocks is 0, so this node keeps all blocks and this answer will not change. "+
				"Decide whether the rebuild below is worth the disk space")
		}
	default:
		lines = append(lines, "FREE TO REMOVE: the settings keep no height of it, and it cannot rebuild flat.db")
	}
	if !report.Free() && report.FreeAt != 0 {
		lines = append(lines, fmt.Sprintf("With these settings queries need it until height %d", report.FreeAt))
	} else if !report.Free() {
		lines = append(lines, "With these settings queries always need it")
	}
	if !report.OnlyOld.Empty() {
		lines = append(lines, fmt.Sprintf("REMOVING IT LOSES heights %d to %d for exports and queries, whether or not the settings keep them",
			report.OnlyOld.First, report.OnlyOld.Last))
	}
	if rebuild {
		lines = append(lines, fmt.Sprintf("REBUILD: if flat.db is damaged, application.db and a replay of %d blocks can make it again. "+
			"Without application.db that takes a state sync or a copy from another node", report.Tip-report.LastIAVL))
	} else if !report.Free() {
		lines = append(lines, fmt.Sprintf("It cannot rebuild a damaged flat.db: block %d is pruned", report.LastIAVL+1))
	}
	_, err = fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}

// beingRebuilt reports whether the operator has put a damaged flat store aside
// and the node has not finished its replacement, which it makes from
// application.db.
func beingRebuilt(dataDir string) (rebuilding bool, err error) {
	damaged := filepath.Join(dataDir, "flat-damaged.db")
	for _, path := range []string{filepath.Join(dataDir, usedFile), damaged} {
		if ok, err := exists(path); err != nil || !ok {
			return false, err
		}
	}
	if done, err := exists(filepath.Join(damaged, "replaced")); err != nil || done {
		return false, err
	}
	if ok, err := exists(filepath.Join(dataDir, flatName+".db")); err != nil || !ok {
		return err == nil, err
	}
	db, err := openToRead(flatName, dataDir)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	recorded, err := flatswitch.Recorded(db.(pebbleBacked).DB())
	return recorded == 0, err
}

// openToRead opens a Pebble database of a stopped node without changing it.
func openToRead(name, dir string) (dbm.DB, error) {
	if openPebble == nil {
		return nil, errors.New("this build does not support Pebble")
	}
	// Pebble opens some GoLevelDB directories without an error.
	engine, err := dbdetect.DetectEngine(filepath.Join(dir, name+".db"))
	if err != nil {
		return nil, err
	}
	if engine != dbdetect.PebbleDB && engine != dbdetect.None {
		return nil, fmt.Errorf("%s.db in %s is a %s database, and this command reads only Pebble here", name, dir, engine)
	}
	db, err := openPebble(name, dir, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
	if err != nil {
		return nil, fmt.Errorf("open %s.db in %s, is the node stopped? Keep application.db until this command can read it: %w", name, dir, err)
	}
	return db, nil
}

// oldestBlock reads the first height in the block store without changing it.
func oldestBlock(dir string, backend dbm.BackendType) (int64, error) {
	var db dbm.DB
	var err error
	switch backend {
	case dbm.PebbleDBBackend:
		db, err = openToRead("blockstore", dir)
	case dbm.GoLevelDBBackend:
		db, err = dbm.NewGoLevelDBWithOpts("blockstore", dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	default:
		return 0, fmt.Errorf("cannot read a block store on %q", backend)
	}
	if err != nil {
		return 0, fmt.Errorf("open the block store in %s: %w", dir, err)
	}
	base := store.LoadBlockStoreState(db).Base
	if err := db.Close(); err != nil {
		return 0, err
	}
	if base == 0 {
		return 0, fmt.Errorf("the block store in %s is empty", dir)
	}
	return base, nil
}

// oldData checks the databases of a stopped node and returns the size of the
// old one in bytes.
func oldData(dataDir string, opts pruningtypes.PruningOptions) (report oldheights.Report, size int64, err error) {
	if owns, err := OwnsStore(dataDir); err != nil {
		return report, 0, err
	} else if !owns {
		return report, 0, errors.New("this node does not run on the flat store: application.db holds its state")
	}
	path := filepath.Join(dataDir, "application.db")
	if found, err := exists(path); err != nil {
		return report, 0, err
	} else if !found {
		return report, 0, oldheights.ErrEmpty
	}
	err = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			size += info.Size()
		}
		return err
	})
	if err != nil {
		return report, 0, err
	}
	flat, err := openToRead(flatName, dataDir)
	if err != nil {
		return report, 0, err
	}
	defer func() { err = errors.Join(err, flat.Close()) }()
	old, err := openToRead("application", dataDir)
	if err != nil {
		return report, 0, err
	}
	defer func() { err = errors.Join(err, old.Close()) }()
	report, err = oldheights.Check(flat.(pebbleBacked).DB(), old, opts)
	return report, size, err
}
