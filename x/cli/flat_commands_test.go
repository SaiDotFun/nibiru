package main_test

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	svrcmd "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/cmd"
	nibid "github.com/NibiruChain/nibiru/v2/x/cli"
)

// The real commands, under both of their names, refuse a node on the flat store.
// rollback works there, see app/server.
func TestNodeCommandsRefuseTheFlatStore(t *testing.T) {
	for _, args := range []string{
		"export", "prune", "tendermint bootstrap-state",
		"node export", "node prune", "node tendermint bootstrap-state",
	} {
		t.Run(args, func(t *testing.T) {
			home := t.TempDir()
			for _, name := range []string{"flat.db", "flat-store.used"} {
				require.NoError(t, os.MkdirAll(filepath.Join(home, "data", name), 0o755))
			}
			root, _ := nibid.NewRootCmdNamed("nibid")
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			root.SetArgs(append(strings.Fields(args), "--home", home))
			err := svrcmd.Execute(root, "", app.DefaultNodeHome)
			require.ErrorContains(t, err, "does not support the flat store yet")
			require.NoDirExists(t, filepath.Join(home, "data", "application.db"))
		})
	}
}
