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
	require.ErrorContains(t, err, "no IAVL root at height 10", "the database itself no longer has it")
}
