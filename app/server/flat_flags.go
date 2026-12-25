//go:build nibiru_flat_upgrade

package server

import (
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/spf13/cobra"
)

func addFlatFlags(cmd *cobra.Command) {
	cmd.Flags().Bool(flatshadow.Flag, false, "Build and follow a flat copy of the application state; the node keeps using IAVL. The copy needs 10 GiB of free disk space to start and deletes itself below 5 GiB. A slow disk delays a commit by at most 100 ms, and the last 100 commits by about 5 s in all; later blocks wait in memory. The copy is given up when 1000 blocks or 64 MiB wait there")
	cmd.Flags().Int64(flatshadow.SwitchFlag, 0, "With --"+flatshadow.Flag+": first height that runs on the flat store. The node exits with code 75 before it and switches when it is started again. A supervisor must restart it after a failure, as systemd does with Restart=on-failure or Restart=always. A node that is still catching up can exit with another failure instead; start it again as well. Keep application.db after the switch: with it and the blocks since, the node can rebuild a damaged flat store. Blocks are never pruned with min-retain-blocks = 0, so when to remove application.db is then your decision (localnet only)")
	cmd.Flags().Bool(flatshadow.CompareFlag, false, "With --"+flatshadow.SwitchFlag+": before the switch, compare the whole copy with application.db once more. The node is down meanwhile, for minutes with millions of records")
	cmd.Flags().Bool(flatshadow.OldHeightsFlag, false, "On the flat store: answer queries for heights before the switch from the node's old application.db, which must stay in place. No effect before the switch")
	cmd.Flags().Bool(flatshadow.StoreFlag, false, "Run the application on the flat store, which changes the app hash (localnet only)")

}
