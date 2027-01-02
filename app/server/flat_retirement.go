package server

import (
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/oldheights"
)

func flatRetirementCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check-old-app-db",
		Short: "Audit every retained flat height on a stopped node (read-only, potentially slow)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			dir := filepath.Join(sdkserver.GetServerContextFromCmd(cmd).Config.RootDir, "data")
			old, err := flatshadow.OpenFrozen(dir)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, old.Close()) }()
			db, err := pebble.Open(filepath.Join(dir, "flat.db"), &pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, db.Close()) }()
			report, err := oldheights.Check(cmd.Context(), db, old)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
}
