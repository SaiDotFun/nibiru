//go:build pebbledb

package iavlprune

// Height `last` stands for U-1. An early release has to keep it whole while it
// deletes older heights, because it is the only source for a repair.

import (
	"errors"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
)

// skipNewest is Above without its first height. It must break that height.
func skipNewest(d *deleter, store string, keep int64) error {
	versions, err := rootsBelow(d.DB, store, last, 1000)
	if err != nil {
		return err
	}
	for i, version := range versions {
		if version <= keep {
			break
		}
		var older int64
		if i+1 < len(versions) {
			older = versions[i+1]
		}
		if err := d.tree(store, version, older); err != nil {
			return err
		}
	}
	return errors.Join(d.flush(), d.close())
}

// missingNodes counts what the tree at height lacks.
func missingNodes(t *testing.T, db dbm.DB, store string, height int64) (missing int) {
	root, err := db.Get(rootKey(store, height))
	require.NoError(t, err)
	require.NotNil(t, root)
	var walk func(hash []byte)
	walk = func(hash []byte) {
		raw, err := db.Get(append(prefix(store, 'n'), hash...))
		require.NoError(t, err)
		if raw == nil {
			missing++
			return
		}
		node, err := iavlnode.Decode(raw, hash)
		require.NoError(t, err)
		if node.Height > 0 {
			walk(node.Left)
			walk(node.Right)
		}
	}
	if len(root) > 0 {
		walk(root)
	}
	return missing
}

// The planted fault: the test has to see it, or a pass below says nothing.
func TestSkippingTheNewestHeightBreaksIt(t *testing.T) {
	db := dbm.NewMemDB()
	chain(t, db, 8)
	require.Zero(t, missingNodes(t, db, "bank", last))
	require.NoError(t, skipNewest(Releaser{DB: db}.deleter(t.Context()), "bank", 20))
	require.NotZero(t, missingNodes(t, db, "bank", last))
}

// The second planted fault: today's Above, used before the copy exists.
func TestAboveRemovesTheRepairSource(t *testing.T) {
	db := dbm.NewMemDB()
	chain(t, db, 8)
	require.NoError(t, Releaser{DB: db}.Above(t.Context(), 20, last+2, last))
	root, err := db.Get(rootKey("bank", last))
	require.NoError(t, err)
	require.Nil(t, root)
}

func TestEarlyReleaseKeepsTheRepairSource(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			db, err := dbm.NewDB("application", backend, t.TempDir())
			require.NoError(t, err)
			defer db.Close()
			keepsTheRepairSource(t, db)
		})
	}
}

func keepsTheRepairSource(t *testing.T, db dbm.DB) {
	states := chain(t, db, 8)
	countNodes := func() int {
		keys, err := keysIn(db, prefix("bank", 'n'), prefix("bank", 'o'), 100000)
		require.NoError(t, err)
		return len(keys)
	}
	before := countNodes()
	oldest := int64(1)
	for _, step := range []struct{ keep, cutoff int64 }{{30, 0}, {21, 5}, {20, 5}, {12, 10}} {
		require.NoError(t, Releaser{DB: db}.Between(t.Context(), step.keep, last))
		if step.cutoff == 0 {
			require.Less(t, countNodes(), before, "Between must remove tree nodes before expiry")
		}
		require.NoError(t, Releaser{DB: db}.Below(t.Context(), step.cutoff))
		root, err := db.Get(rootKey("bank", step.keep+1))
		require.NoError(t, err)
		require.Nil(t, root)
		info, err := db.Get(commitInfoKey(step.keep + 1))
		require.NoError(t, err)
		require.Nil(t, info)
		oldest = max(step.cutoff, 1)
		requireKept(t, db, states, oldest, step.keep, false)
		requireKept(t, db, states, last, last, false)
	}
	// Then U-1 goes too. An exact check finds any node that was left behind.
	require.NoError(t, Releaser{DB: db}.Above(t.Context(), 12, last+2, last))
	requireKept(t, db, states, oldest, 12, true)
}

func TestEarlyReleaseResumesAfterAKillAtEveryBatch(t *testing.T) {
	defer func(keys int) { batchKeys = keys }(batchKeys)
	batchKeys = 7
	source := dbm.NewMemDB()
	states := chain(t, source, 8)
	const keep = 12
	for batches := 0; ; batches++ {
		db := copyDB(t, source)
		err := Releaser{DB: &dyingDB{DB: db, batches: batches}}.Between(t.Context(), keep, last)
		if err != nil {
			require.ErrorIs(t, err, errKilled)
		}
		requireKept(t, db, states, last, last, false) // the repair source, right after the kill
		requireKept(t, db, states, 1, keep, false)
		require.NoError(t, Releaser{DB: db}.Between(t.Context(), keep, last))
		requireKept(t, db, states, last, last, false)
		require.NoError(t, Releaser{DB: db}.Above(t.Context(), keep, last+2, last))
		requireKept(t, db, states, 1, keep, true)
		if err == nil {
			require.Greater(t, batches, 10)
			return
		}
	}
}
