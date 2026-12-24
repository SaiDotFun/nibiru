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
	return &cobra.Command{
		Use:   "flat-status",
		Short: "Say whether this running node is ready to switch to the flat store",
		Long: fmt.Sprintf(`Say whether this running node is ready to switch to the flat store.

Run it on the node's machine before the switch height, while the node runs with
--%s and --%s. It prints the status that the node writes every
few seconds as one line of JSON. The exit code is 0 only if the node is ready.
Otherwise the error says what is missing. Without a current status it prints no
JSON.

Compare switch_height on all validators: they must switch at the same height.`,
			flatshadow.Flag, flatshadow.SwitchFlag),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			dataDir := filepath.Join(sdkserver.GetServerContextFromCmd(cmd).Config.RootDir, "data")
			status, err := flatshadow.ReadStatus(dataDir)
			if err != nil {
				return err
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
}
