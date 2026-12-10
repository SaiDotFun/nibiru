package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultResetKeepsAppData(t *testing.T) {
	// Run the command with a fresh set of Cobra flags and Viper settings.
	if os.Getenv("TEST_NIBIRU_BFT_RESET") == "1" {
		os.Args = []string{"nibiru-bft", "unsafe-reset-all"}
		main()
		return
	}

	home := t.TempDir()
	appData := filepath.Join(home, ".nibid", "data", "application.db")
	bftData := filepath.Join(home, ".cometbft", "data", "blockstore.db")
	for _, path := range []string{appData, bftData} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
	}

	binary, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(binary, "-test.run=^TestDefaultResetKeepsAppData$")
	cmd.Env = []string{"HOME=" + home, "TEST_NIBIRU_BFT_RESET=1"}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoFileExists(t, bftData)
	contents, err := os.ReadFile(appData)
	require.NoError(t, err)
	require.Equal(t, "original", string(contents))
}
