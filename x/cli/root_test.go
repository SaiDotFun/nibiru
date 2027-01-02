package main_test

import (
	"bytes"
	"testing"

	// Nibiru
	"github.com/NibiruChain/nibiru/v2/app"
	nibid "github.com/NibiruChain/nibiru/v2/x/cli"

	// Cosmos-SDK
	svrcmd "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/cmd"

	// Tendermint
	"github.com/stretchr/testify/require"
)

func TestMainnetBuildOptOutRemoved(t *testing.T) {
	root, _ := nibid.NewRootCmd()
	start, _, err := root.Find([]string{"start"})
	require.NoError(t, err)
	require.Equal(t, "start", start.Name())
	require.ErrorContains(t, start.ParseFlags([]string{"--unsafe-skip-mainnet-build-check"}), "unknown flag")
}

func TestRootCmdConfig(t *testing.T) {
	home := t.TempDir()
	rootCmd, _ := nibid.NewRootCmd()
	rootCmd.SetArgs([]string{
		"config",
		"query-mode",
		"direct",
		"--home",
		home,
	})
	require.NoError(t, svrcmd.Execute(rootCmd, "", app.DefaultNodeHome))

	rootCmd, _ = nibid.NewRootCmd()
	output := bytes.NewBuffer(nil)
	rootCmd.SetOut(output)
	rootCmd.SetArgs([]string{
		"config",
		"query-mode",
		"--home",
		home,
	})

	// `nibiru` is the npm launcher of this binary. A cobra alias on the root
	// command does nothing, so the root has none.
	require.Empty(t, rootCmd.Aliases)

	require.NoError(t, svrcmd.Execute(rootCmd, "", app.DefaultNodeHome))
	require.Equal(t, "direct\n", output.String())
}

func TestSearchHelpWithRootConfig(t *testing.T) {
	for _, parent := range []string{"query", "tx"} {
		t.Run(parent, func(t *testing.T) {
			rootCmd, _ := nibid.NewRootCmdNamed("nibiru")
			var output bytes.Buffer
			rootCmd.SetOut(&output)
			rootCmd.SetArgs([]string{parent, "search", "--home", t.TempDir()})
			require.NoError(t, svrcmd.Execute(rootCmd, "", app.DefaultNodeHome))
			require.Contains(t, output.String(), "Search indexed chain data")
			require.Contains(t, output.String(), "nibiru "+parent+" search --gql")
			require.Contains(t, output.String(), "nibiru "+parent+" search --schema")
		})
	}
}

func TestFeeGranterDisabled(t *testing.T) {
	root, _ := nibid.NewRootCmd()
	path := []string{"tx", "bank", "send"}
	send, rest, err := root.Find(path)
	require.NoError(t, err)
	require.Empty(t, rest)
	require.NotContains(t, send.UsageString(), "--fee-granter")
	root.SetArgs(append(path, "alice", "bob", "1unibi", "--fee-granter=sponsor", "--generate-only"))
	require.ErrorContains(t, root.Execute(), "unknown flag: --fee-granter")
}

func TestSDKCommandRejectsFeeGranter(t *testing.T) {
	root, _ := nibid.NewRootCmd()
	path := []string{"tx", "gov", "deposit"}
	deposit, rest, err := root.Find(path)
	require.NoError(t, err)
	require.Empty(t, rest)
	require.NotContains(t, deposit.UsageString(), "--fee-granter")
	root.SetArgs(append(path, "1", "1unibi", "--fee-granter=sponsor", "--generate-only"))
	require.ErrorContains(t, root.Execute(), "unknown flag: --fee-granter")
}
