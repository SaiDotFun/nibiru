//go:build pebbledb

package rootmulti_test

import (
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
)

// An interruption can occur before the first store finishes importing.
func TestInterruptedSnapshotRestore(t *testing.T) {
	dir := t.TempDir()
	db, err := dbm.NewDB("application", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	require.NoError(t, rootmulti.NewStore(db, log.NewNopLogger()).BeginRestore())
	require.NoError(t, db.Close())

	db, err = dbm.NewDB("application", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	defer db.Close()
	store := rootmulti.NewStore(db, log.NewNopLogger())
	require.ErrorContains(t, store.LoadLatestVersion(), "incomplete snapshot restore")
	require.ErrorContains(t, store.LoadLatestVersionAndUpgrade(nil), "incomplete snapshot restore")
	require.ErrorContains(t, store.LoadVersion(0), "incomplete snapshot restore")
}
