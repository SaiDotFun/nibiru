package snapshot

import (
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
)

const flagAppHash = "app-hash"

// RestoreSnapshotCmd returns a command to restore a snapshot
func RestoreSnapshotCmd(appCreator servertypes.AppCreator) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restore <height> <format>",
		Short: "Restore app state from local snapshot",
		Long: `Restore app state from local snapshot.

The flat store needs --app-hash and installs the state only if it matches. Take
the hash from a source you trust: it is app_hash in the header of the block
after the snapshot height.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := server.GetServerContextFromCmd(cmd)

			height, err := strconv.ParseUint(args[0], 10, 64)
			if err != nil {
				return err
			}
			format, err := strconv.ParseUint(args[1], 10, 32)
			if err != nil {
				return err
			}

			appHashHex, err := cmd.Flags().GetString(flagAppHash)
			if err != nil {
				return err
			}
			appHash, err := hex.DecodeString(appHashHex)
			if err != nil {
				return fmt.Errorf("--%s: %w", flagAppHash, err)
			}

			home := ctx.Config.RootDir
			db, err := openDB(home, server.GetAppDBBackend(ctx.Viper))
			if err != nil {
				return err
			}
			app := appCreator(ctx.Logger, db, nil, ctx.Viper)

			sm := app.SnapshotManager()
			return sm.RestoreLocalSnapshot(height, uint32(format), appHash)
		},
	}
	cmd.Flags().String(flagAppHash, "", "Trusted app hash for the snapshot height, in hex")
	return cmd
}

func openDB(rootDir string, backendType dbm.BackendType) (dbm.DB, error) {
	dataDir := filepath.Join(rootDir, "data")
	return dbm.NewDB("application", backendType, dataDir)
}
