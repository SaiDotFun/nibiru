//go:build nibiru_flat_staged

package server

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// flatStatusCmd tells whether a running node is ready to switch to the flat
// store. It opens no database, because the node holds them.
func flatStatusCmd() *cobra.Command {
	var expected int64
	cmd := &cobra.Command{
		Use:   "flat-status",
		Short: "Say whether this running node is ready to switch to the flat store",
		Long: fmt.Sprintf(`Say whether this running node is ready to switch to the flat store.

Run it on the node's machine before the switch height, while the node runs with
--%s and --%s. It prints the status that the node writes every
few seconds as one line of JSON. The exit code is 0 only if the node is ready.
Otherwise the error says what is missing. Without a current status it prints no
JSON.

Use --expect-height with the agreed first flat block. A mismatch returns an
error without printing a ready status. Every validator must use the same height.`,
			flatshadow.Flag, flatshadow.SwitchFlag),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if cmd.Flags().Changed("expect-height") && expected <= 0 {
				return fmt.Errorf("--expect-height must be positive")
			}
			dataDir := filepath.Join(sdkserver.GetServerContextFromCmd(cmd).Config.RootDir, "data")
			status, err := flatshadow.ReadStatus(dataDir)
			if err != nil {
				return err
			}
			if expected > 0 && status.SwitchHeight != expected {
				return fmt.Errorf("node reports switch height %d, expected %d", status.SwitchHeight, expected)
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(status); err != nil {
				return err
			}
			if !status.Ready {
				return fmt.Errorf("not ready to switch: %s", status.Missing)
			}
			cmd.PrintErrf("ready to switch at height %d\n", status.SwitchHeight)
			return nil
		},
	}
	cmd.Flags().Int64Var(&expected, "expect-height", 0, "Require the node to report this first flat block")
	return cmd
}
