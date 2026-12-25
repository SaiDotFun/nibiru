//go:build pebbledb

package flatshadow

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
)

func TestDiscardRefusesANodesState(t *testing.T) {
	for _, mark := range []string{"", usedFile} {
		dir := t.TempDir()
		s := &Shadow{dataDir: dir}
		require.NoError(t, os.Mkdir(s.path(flatName), 0o755))
		if mark != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ownedFile), nil, 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, mark), nil, 0o600))
		}
		require.ErrorContains(t, s.discard(), "not a copy that may be deleted")
		require.DirExists(t, s.path(flatName))
	}
}

func TestOnlyDamageLeadsToANewImport(t *testing.T) {
	require.ErrorIs(t, importAfter(pebble.ErrCorruption), flatswitch.ErrNotReady)
	difference := errors.Join(&live.Difference{Height: 2}, pebble.ErrCorruption)
	require.NotErrorIs(t, importAfter(difference), flatswitch.ErrNotReady)
	require.NoError(t, importAfter(nil))
}

func TestWayBackWithoutTheOldDatabase(t *testing.T) {
	dir := t.TempDir()
	require.Contains(t, WayBack(dir), "state sync")
	require.NotContains(t, WayBack(dir), "rename")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0o700))
	require.Contains(t, WayBack(dir), "if that still has the state", "it cannot be read")
}
