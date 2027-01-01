//go:build pebbledb

package dbconvert

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

// A node imported offline from GoLevelDB runs on the flat store, and its old
// application.db is still GoLevelDB. That database answers heights before the
// switch, and only through Pebble, so it is converted like the others.
func TestFlatNodeConvertsItsOldApplicationDatabase(t *testing.T) {
	home, want := newHome(t)
	markFlat(t, home)
	require.NoError(t, Run(options(home)))
	requireConverted(t, home, want)
}

// One that cannot be converted does not stop the others, and the log names it.
func TestFlatNodeReportsAnOldApplicationDatabaseItCannotConvert(t *testing.T) {
	home, want := newHome(t)
	markFlat(t, home)
	old := filepath.Join(home, "data", "application.db")
	require.NoError(t, os.RemoveAll(old))
	require.NoError(t, os.MkdirAll(old, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(old, "unknown"), []byte("x"), 0o600))

	var out bytes.Buffer
	o := options(home)
	o.Logger = log.NewTMLogger(log.NewSyncWriter(&out))
	require.NoError(t, Run(o))
	require.Equal(t, want["blockstore.db"], readPebble(t, filepath.Join(home, "data", "blockstore.db")))
	require.FileExists(t, filepath.Join(old, "unknown"))
	require.Contains(t, out.String(), old)
}

// Without room for the copy, the error says that this database is not vital.
func TestFlatNodeCanGiveItsOldApplicationDatabaseUp(t *testing.T) {
	home, _ := newHome(t)
	real := vfs.Default
	t.Cleanup(func() { vfs.Default = real })
	vfs.Default = fullDisk{real}
	advice := filepath.Join(home, "data", "application.db") + " can be moved away"
	err := Run(options(home))
	require.Error(t, err)
	require.NotContains(t, err.Error(), advice, "it is the state of a node on IAVL")
	markFlat(t, home)
	require.ErrorContains(t, Run(options(home)), advice)
}

type fullDisk struct{ vfs.FS }

func (fullDisk) GetDiskUsage(string) (vfs.DiskUsage, error) { return vfs.DiskUsage{}, nil }

func markFlat(t *testing.T, home string) {
	data := filepath.Join(home, "data")
	require.NoError(t, os.Mkdir(filepath.Join(data, "flat.db"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(data, "flat-store.used"), nil, 0o600))
}

func TestFlatStartWithInaccessibleHistory(t *testing.T) {
	home, _ := newHome(t)
	old := filepath.Join(home, "data", "application.db")
	require.NoError(t, os.Rename(old, old+".saved"))
	require.NoError(t, os.Symlink(old, old))
	require.Error(t, BeforeStart(serverContext(home, false), true))
	markFlat(t, home)
	require.NoError(t, BeforeStart(serverContext(home, false), true))
	require.Error(t, BeforeStart(serverContext(home, true), true))
}
