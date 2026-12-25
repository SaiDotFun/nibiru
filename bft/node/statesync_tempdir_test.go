package node

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
)

func startStateSyncIn(tempDir string) error {
	config := cfg.DefaultStateSyncConfig()
	config.TempDir = tempDir
	ssR := statesync.NewReactor(*config, nil, nil, statesync.NopMetrics())
	return startStateSync(ssR, nil, nil, config, nil, nil, sm.State{})
}

func TestStartStateSyncChecksTempDir(t *testing.T) {
	dir := t.TempDir()
	missing, file := filepath.Join(dir, "missing"), filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	err := startStateSyncIn(missing)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "statesync.temp_dir")
	require.ErrorContains(t, err, missing)
	require.NoDirExists(t, missing)

	err = startStateSyncIn(file)
	require.ErrorIs(t, err, syscall.ENOTDIR)
	require.ErrorContains(t, err, "statesync.temp_dir")
	require.ErrorContains(t, err, file)

	// These pass the check and stop at the next step: there are no RPC servers.
	for _, valid := range []string{"", dir} {
		require.ErrorContains(t, startStateSyncIn(valid), "failed to set up light client state provider")
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the check must remove its file")
}

func TestStartStateSyncNeedsWritableTempDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a directory without write permission")
	}
	readOnly := filepath.Join(t.TempDir(), "read-only")
	require.NoError(t, os.Mkdir(readOnly, 0o500))
	err := startStateSyncIn(readOnly)
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorContains(t, err, "statesync.temp_dir")
	require.ErrorContains(t, err, readOnly)
}

func TestStartStateSyncChecksSystemTempDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)
	err := startStateSyncIn("")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "statesync.temp_dir")
	require.ErrorContains(t, err, missing)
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
