package server

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// RefuseFlatStore wraps a command that opens data/application.db. On a node
// whose state is in data/flat.db that database is out of date, so the command
// returns an error before it opens anything.
func RefuseFlatStore(cmd *cobra.Command) *cobra.Command {
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Name() == "bootstrap-state" {
			// It reads the application's height only if none is given.
			if height, err := cmd.Flags().GetInt64("height"); err == nil && height != 0 {
				return run(cmd, args)
			}
		}
		dataDir := filepath.Join(sdkserver.GetServerContextFromCmd(cmd).Config.RootDir, "data")
		flat, err := flatshadow.OwnsStore(dataDir)
		if err != nil {
			return err
		}
		if flat {
			return fmt.Errorf("%s does not support the flat store yet: this node's state is in %s, "+
				"and application.db stops at the last IAVL block",
				cmd.Name(), filepath.Join(dataDir, "flat.db"))
		}
		return run(cmd, args)
	}
	return cmd
}
