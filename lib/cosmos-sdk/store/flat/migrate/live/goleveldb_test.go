//go:build pebbledb

package live

import (
	"context"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"

	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
)

// The node commits, prunes the imported height and compacts while the import
// reads. Only a snapshot still has that height.
func TestImportFromGoLevelDBSnapshot(t *testing.T) {
	// Small files, so that compaction rewrites them all the time.
	db, err := dbm.NewGoLevelDBWithOpts("application", t.TempDir(), &opt.Options{
		WriteBuffer: 16 << 10, CompactionTableSize: 16 << 10, CompactionTotalSize: 64 << 10, NoSync: true,
	})
	require.NoError(t, err)
	defer db.Close()
	c := newChain(t, db, true)
	c.store.SetPruning(pruningtypes.NewCustomPruningOptions(2, 10))
	c.commitTo(10)
	src, release, err := GoLevelDBSnapshot(db.DB())
	require.NoError(t, err)
	defer release()

	dst, steps := dbm.NewMemDB(), 0
	_, err = Import(context.Background(), src, dst, Options{
		Workers: 1, shardRecords: testShard,
		Progress: func(Progress) {
			if steps++; steps <= 5 {
				c.commitTo(len(c.states) + 4)
				require.NoError(t, db.DB().CompactRange(util.Range{}))
			}
		},
	})
	require.NoError(t, err)
	require.Greater(t, steps, 10, "the import must go on after the height is pruned")
	requireImported(t, c, dst, 10)

	_, err = Import(context.Background(), db, dbm.NewMemDB(), Options{Height: 10})
	require.ErrorIs(t, err, ErrIncomplete, "the database itself no longer has the height")
	require.ErrorContains(t, err, "height 10")
}

// Without a snapshot the node can prune the height during the import.
func TestImportFailsWhenItsHeightIsPruned(t *testing.T) {
	db, err := dbm.NewGoLevelDB("application", t.TempDir())
	require.NoError(t, err)
	defer db.Close()
	c := newChain(t, db, true)
	c.store.SetPruning(pruningtypes.NewCustomPruningOptions(2, 10))
	c.commitTo(10)

	dst, pruned := dbm.NewMemDB(), false
	_, err = Import(context.Background(), db, dst, Options{
		Workers: 1, shardRecords: testShard,
		Progress: func(Progress) {
			if !pruned {
				pruned = true
				c.commitTo(30)
			}
		},
	})
	require.ErrorIs(t, err, ErrIncomplete)
	require.ErrorContains(t, err, "height 10")
	done, err := Completed(dst)
	require.NoError(t, err)
	require.Nil(t, done, "a part of a height must not pass for an import")

	// Trying again cannot help, and says so. A new import can.
	_, err = Import(context.Background(), db, dst, Options{})
	require.ErrorIs(t, err, ErrIncomplete)
	dst = dbm.NewMemDB()
	_, err = Import(context.Background(), db, dst, Options{})
	require.NoError(t, err)
	requireImported(t, c, dst, 30)
}
