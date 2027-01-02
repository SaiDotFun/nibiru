//go:build pebbledb

package flatshadow

import (
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

// openMain opens dir as the application's own store and returns its height.
func openMain(t *testing.T, dir string, stateSync bool) int64 {
	db, err := OpenStore(dir, stateSync, log.NewNopLogger())
	require.NoError(t, err)
	option, err := StoreOption(db, log.NewNopLogger())
	require.NoError(t, err)
	flatApp := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, option)
	closeStore, err := CloseStore(flatApp)
	require.NoError(t, err)
	height := flatApp.LastBlockHeight()
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
	return height
}

func TestOpenAnImportAsTheMainStore(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	_, err := CloseStore(n.app)
	require.ErrorContains(t, err, "did not select the flat store")

	dir := t.TempDir()
	db, _, err := (&Shadow{dataDir: dir}).openFlat()
	require.NoError(t, err)
	_, err = live.Import(t.Context(), n.db, db, live.Options{})
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = OpenStore(dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "import it first")
	// State sync must not hide an import that was not adopted.
	db, err = OpenStore(dir, true, log.NewNopLogger())
	require.NoError(t, err)
	store := multi.NewStore(db.(pebbleBacked).DB(), log.NewNopLogger())
	require.ErrorContains(t, store.LoadLatestVersion(), "finish the import first")
	require.NoError(t, store.Close())
	require.NoError(t, db.Close())

	db, raw, err := (&Shadow{dataDir: dir}).openFlat()
	require.NoError(t, err)
	_, err = multi.Adopt(raw, n.height, n.time)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.Equal(t, n.height, openMain(t, dir, false))
	require.Equal(t, n.height, openMain(t, dir, true))
}

func TestOnlyStateSyncStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	_, err := OpenStore(dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "no imported state")
	require.NoDirExists(t, filepath.Join(dir, "flat.db"))

	require.Zero(t, openMain(t, dir, true))
	_, err = OpenStore(dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, "import it first")

	// A restore that was cut off starts over.
	db, raw, err := (&Shadow{dataDir: dir}).openFlat()
	require.NoError(t, err)
	require.NoError(t, raw.Set(flat.MetaKey("restore/unfinished"), nil, pebble.Sync))
	require.NoError(t, raw.Set([]byte{flat.NSLive, 1}, []byte("x"), pebble.Sync))
	require.NoError(t, db.Close())
	require.Zero(t, openMain(t, dir, true))
}
