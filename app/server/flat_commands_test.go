//go:build pebbledb

package server

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/pruning"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
)

// Commands that open application.db must refuse a node on the flat store and
// reach the application on every other node.
func TestCommandsRefuseTheFlatStore(t *testing.T) {
	const opened = "application.db was opened"
	newApp := func(log.Logger, dbm.DB, io.Writer, types.AppOptions) types.Application { panic(opened) }
	export := func(
		log.Logger, dbm.DB, io.Writer, int64, bool, []string, types.AppOptions, []string,
	) (types.ExportedApp, error) {
		return types.ExportedApp{}, errors.New(opened)
	}
	for _, name := range []string{"export", "rollback", "prune", "tendermint bootstrap-state"} {
		for state, files := range map[string][]string{
			"iavl":   nil,
			"shadow": {"flat.db", "flat-shadow.owned"},
			"import": {"flat.db"}, // not started on yet, so IAVL is current
			"flat":   {"flat.db", "flat-store.used"},
			"lost":   {"flat-store.used"}, // for example, its disk is not mounted
		} {
			t.Run(name+"/"+state, func(t *testing.T) {
				ctx := sdkserver.NewDefaultContext()
				ctx.Config.SetRoot(t.TempDir())
				data := filepath.Join(ctx.Config.RootDir, "data")
				for _, dir := range append(files, "../config") {
					require.NoError(t, os.MkdirAll(filepath.Join(data, dir), 0o755))
				}
				require.NoError(t, (&cmttypes.GenesisDoc{ChainID: "nibiru-localnet-0"}).SaveAs(ctx.Config.GenesisFile()))

				cmd := nodeCommand(t, name, newApp, export)
				if cmd.Flags().Lookup("home") != nil {
					require.NoError(t, cmd.Flags().Set("home", ctx.Config.RootDir))
				}
				ctx.Viper.Set("home", ctx.Config.RootDir)
				cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
				run := func() (err error) {
					defer func() {
						if p := recover(); p != nil {
							require.Equal(t, opened, p)
							err = errors.New(opened)
						}
					}()
					return cmd.RunE(cmd, nil)
				}
				if err := run(); state == "lost" {
					require.ErrorContains(t, err, filepath.Join(data, "flat.db"))
				} else if state != "flat" {
					require.ErrorContains(t, err, opened)
					return
				} else if name == "rollback" {
					require.ErrorContains(t, err, "no blockstore found") // it took the flat path
					require.NoDirExists(t, filepath.Join(data, "blockstore.db"))
				} else if name == "export" {
					require.ErrorContains(t, err, "no adopted state") // it took the flat path
				} else {
					require.ErrorContains(t, err, cmd.Name()+" does not support the flat store yet")
				}
				_, err := os.Stat(filepath.Join(data, "application.db"))
				require.ErrorIs(t, err, os.ErrNotExist)
			})
		}
	}
}

func nodeCommand(t *testing.T, name string, newApp types.AppCreator, export types.AppExporter) *cobra.Command {
	root := &cobra.Command{Use: "nibid"}
	root.AddCommand(NodeCommands(StartOptions{AppCreator: newApp}, export, func(*cobra.Command) {})...)
	root.AddCommand(RefuseFlatStore(pruning.Cmd(newApp, "")))
	cmd, _, err := root.Find(strings.Fields(name))
	require.NoError(t, err)
	return cmd
}
