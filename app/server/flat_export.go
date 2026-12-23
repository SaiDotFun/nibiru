package server

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
)

// exportCmd is the SDK's export, which also works on the flat store.
func exportCmd(appExport types.AppExporter, defaultNodeHome string) *cobra.Command {
	cmd := sdkserver.ExportCmd(appExport, defaultNodeHome)
	cmd.Long = `Export state to JSON. Stop the node first.

On a node that runs on the flat store, heights before its history come from the
old application.db, which is only read. Without that database they are refused.
`
	return onFlatStore(cmd, func(cmd *cobra.Command, dataDir string) (err error) {
		ctx := sdkserver.GetServerContextFromCmd(cmd)
		db, err := flatshadow.OpenStore(dataDir, false, ctx.Logger)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, db.Close()) }()
		ctx.Viper.Set(flatshadow.StoreFlag, true) // appExport chooses the store by it
		return sdkserver.Export(cmd, db, appExport)
	})
}
