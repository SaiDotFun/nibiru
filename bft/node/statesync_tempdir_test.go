package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
)

func TestStartStateSyncChecksTempDir(t *testing.T) {
	dir := t.TempDir()
	missing, file := filepath.Join(dir, "missing"), filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	start := func(tempDir string) error {
		config := cfg.DefaultStateSyncConfig()
		config.TempDir = tempDir
		ssR := statesync.NewReactor(*config, nil, nil, statesync.NopMetrics())
		return startStateSync(ssR, nil, nil, config, nil, nil, sm.State{})
	}

	err := start(missing)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "statesync.temp_dir")
	require.ErrorContains(t, err, missing)
	require.NoDirExists(t, missing)

	err = start(file)
	require.ErrorContains(t, err, "statesync.temp_dir")
	require.ErrorContains(t, err, file+"\" is not a directory")

	// These pass the check and stop at the next step: there are no RPC servers.
	for _, valid := range []string{"", dir} {
		require.ErrorContains(t, start(valid), "failed to set up light client state provider")
	}
}

func TestNodeWithoutStateSyncIgnoresTempDir(t *testing.T) {
	config := test.ResetTestRoot("node_statesync_tempdir_test")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""
	config.StateSync.TempDir = filepath.Join(config.RootDir, "missing")
	require.False(t, config.StateSync.Enable)

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	require.NoError(t, n.Start())
	require.NoError(t, n.Stop())
}
