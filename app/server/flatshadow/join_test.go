//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

// chooseJoin is the store choice of a node that starts with state sync on.
func chooseJoin(t *testing.T, dir string) (bool, error) {
	return ChooseActivation(t.Context(), dir, "nibiru-localnet-0", true, nil, func() (dbm.DB, error) {
		return dbm.NewDB("application", engine, dir)
	}, log.NewNopLogger(), nil)
}

// A new node that is killed while it creates flat.db has no state yet. Its next
// start must join on flat again. On IAVL it would create application.db, and
// every later start would then stay there.
func TestInterruptedJoin(t *testing.T) {
	t.Setenv(scheduleEnv, joinChild)
	for _, stop := range []string{"no kill", "directory only", "empty database"} {
		t.Run(stop, func(t *testing.T) {
			dir := t.TempDir()
			staysOnFlat := func() {
				t.Helper()
				flat, err := chooseJoin(t, dir)
				require.NoError(t, err)
				assert.True(t, flat, "an interrupted join must stay on the flat store")
				assert.NoDirExists(t, filepath.Join(dir, "application.db"))
				if t.Failed() {
					t.FailNow()
				}
			}
			if stop != "no kill" {
				// Kill the first start and then its retry.
				for range 2 {
					killAt(t, dir, "released")
					require.DirExists(t, filepath.Join(dir, "flat.db"))
					require.NoFileExists(t, filepath.Join(dir, usedFile))
					if stop == "directory only" {
						// Pebble makes the directory before the database.
						require.NoError(t, os.RemoveAll(filepath.Join(dir, "flat.db")))
						require.NoError(t, os.Mkdir(filepath.Join(dir, "flat.db"), 0o700))
					}
					staysOnFlat()
				}
			}
			staysOnFlat()
			require.Zero(t, openMain(t, dir, true))
			require.FileExists(t, filepath.Join(dir, usedFile))
			staysOnFlat()
		})
	}
}

// State sync being on does not make a home new.
func TestJoinNeedsANewHome(t *testing.T) {
	createFlat := func(t *testing.T, dir string) {
		db, _, err := (&Shadow{dataDir: dir, logger: log.NewNopLogger()}).openFlat()
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}
	t.Run("unexplained flat store", func(t *testing.T) {
		dir := t.TempDir()
		createFlat(t, dir)
		join, err := snapshotJoin(dir, true, nil)
		require.NoError(t, err)
		require.False(t, join)
	})
	t.Run("missing disk", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, usedFile), nil, 0o600))
		_, err := chooseJoin(t, dir)
		require.ErrorContains(t, err, "restore or mount it")
		require.NoDirExists(t, filepath.Join(dir, "application.db"))
		require.NoDirExists(t, filepath.Join(dir, "flat.db"))
	})
	t.Run("old home", func(t *testing.T) {
		dir := t.TempDir()
		createFlat(t, dir)
		require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0o700))
		join, err := snapshotJoin(dir, true, nil)
		require.NoError(t, err)
		require.False(t, join)
	})
}

// The mark of an interrupted join covers only the empty database that the join
// created, in a home that has nothing else.
func TestInterruptedJoinRefusals(t *testing.T) {
	t.Setenv(scheduleEnv, joinChild)
	interrupted := func(t *testing.T, step string) string {
		dir := t.TempDir()
		killAt(t, dir, step)
		require.FileExists(t, filepath.Join(dir, joinFile))
		return dir
	}
	t.Run("marked before the database", func(t *testing.T) {
		dir := interrupted(t, "joining")
		require.NoDirExists(t, filepath.Join(dir, "flat.db"))
		flat, err := chooseJoin(t, dir)
		require.NoError(t, err)
		require.True(t, flat)
	})
	for _, name := range []string{"state.db", "blockstore.db", damagedName + ".db", ownedFile} {
		t.Run(name, func(t *testing.T) {
			dir := interrupted(t, "released")
			require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o700))
			_, err := chooseJoin(t, dir)
			require.ErrorContains(t, err, "state sync over")
			require.NoDirExists(t, filepath.Join(dir, "application.db"))
		})
	}
	t.Run("records", func(t *testing.T) {
		dir := interrupted(t, "released")
		db, raw, err := (&Shadow{dataDir: dir, logger: log.NewNopLogger()}).openFlat()
		require.NoError(t, err)
		require.NoError(t, raw.Set([]byte("x"), nil, pebble.Sync))
		require.NoError(t, db.Close())
		_, err = chooseJoin(t, dir)
		require.ErrorContains(t, err, "over the records")
		require.NoDirExists(t, filepath.Join(dir, "application.db"))
	})
	t.Run("old home", func(t *testing.T) {
		dir := interrupted(t, "released")
		require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0o700))
		join, err := snapshotJoin(dir, true, nil)
		require.NoError(t, err)
		require.False(t, join)
	})
	t.Run("state sync turned off", func(t *testing.T) {
		join, err := snapshotJoin(interrupted(t, "released"), false, nil)
		require.NoError(t, err)
		require.False(t, join)
	})
	t.Run("used store goes missing", func(t *testing.T) {
		dir := interrupted(t, "used") // both marks are left
		require.FileExists(t, filepath.Join(dir, usedFile))
		require.NoError(t, os.RemoveAll(filepath.Join(dir, "flat.db")))
		_, err := chooseJoin(t, dir)
		require.ErrorContains(t, err, "restore or mount it")
		require.NoDirExists(t, filepath.Join(dir, "application.db"))
	})
	t.Run("mark removed", func(t *testing.T) {
		dir := interrupted(t, "used")
		require.Zero(t, openMain(t, dir, true))
		require.NoFileExists(t, filepath.Join(dir, joinFile))
	})
}

func TestJoinBeforeCurrent(t *testing.T) {
	for _, extra := range []string{"", "000002.sst", "000003.log"} {
		t.Run("manifest/"+extra, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "flat.db")
			require.NoError(t, os.Mkdir(path, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, joinFile), nil, 0600))
			for _, name := range []string{"LOCK", "MANIFEST-000001", "CURRENT.000001.dbtmp", "temporary.000001.dbtmp", extra} {
				if name != "" {
					require.NoError(t, os.WriteFile(filepath.Join(path, name), nil, 0600))
				}
			}
			for range 2 {
				flat, err := chooseJoin(t, dir)
				if extra != "" {
					require.Error(t, err)
					require.FileExists(t, filepath.Join(path, extra))
					continue
				}
				require.NoError(t, err)
				require.True(t, flat)
				owned, err := OwnsStore(dir)
				require.NoError(t, err)
				require.False(t, owned)
				flat, err = ChooseActivation(t.Context(), dir, "nibiru-localnet-0", false, nil, func() (dbm.DB, error) {
					return dbm.NewMemDB(), nil
				}, log.NewNopLogger(), nil)
				require.NoError(t, err)
				require.False(t, flat)
			}
		})
	}
}
