package multi

import (
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// importIAVL commits heights 1 to 3 on IAVL and writes the last one to db in
// the records that flat/migrate/live leaves behind. It returns the IAVL ID.
func importIAVL(t *testing.T, db *pebble.DB) types.CommitID {
	t.Helper()
	source := dbm.NewMemDB()
	iavl := rootmulti.NewStore(source, log.NewNopLogger())
	keys := map[string]*types.KVStoreKey{}
	for _, name := range []string{"bank", "empty"} {
		keys[name] = types.NewKVStoreKey(name)
		iavl.MountStoreWithDB(keys[name], types.StoreTypeIAVL, nil)
	}
	require.NoError(t, iavl.LoadLatestVersion())
	var id types.CommitID
	for _, value := range []string{"1", "2", "3"} {
		iavl.GetCommitKVStore(keys["bank"]).Set([]byte("a"), []byte(value))
		id = iavl.Commit()
	}

	batch := db.NewBatch()
	defer batch.Close()
	for name, key := range keys {
		builder := lthash.NewBuilder(name)
		it := iavl.GetCommitKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			require.NoError(t, batch.Set(flat.LiveKey(name, it.Key()), it.Value(), nil))
			require.NoError(t, builder.Add(it.Key(), it.Value()))
		}
		require.NoError(t, it.Close())
		sum := builder.Summary()
		require.NoError(t, batch.Set(flat.SummaryKey(name), sum[:], nil))
	}
	info, err := source.Get([]byte("s/3"))
	require.NoError(t, err)
	require.NoError(t, batch.Set(sourceKey(), info, nil))
	require.NoError(t, batch.Set(flat.MetaKey("backfill/oldest"), encodeHeight(3), nil))
	require.NoError(t, batch.Commit(pebble.Sync))
	return id
}

// TestHandoff loses power before and after the first flat commit. Until that
// commit is on disk, the node must report the IAVL hash, which the header at
// height 4 carries.
func TestHandoff(t *testing.T) {
	fs := vfs.NewStrictMem()
	// The parent directory entry must survive a power loss too.
	require.NoError(t, fs.MkdirAll("application.db", 0o755))
	root, err := fs.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	db := openDB(t, fs)
	source := importIAVL(t, db)
	_, err = Adopt(db, 2, blockTime(2))
	require.ErrorContains(t, err, "the import has height 3")
	adopted, err := Adopt(db, 3, blockTime(3))
	require.NoError(t, err)
	require.NotEqual(t, source, adopted)

	var s *Store
	// restart loses what was not synced, or everything after the last call of
	// keep, and checks the commit ID that consensus would see.
	restart := func(want types.CommitID, active int64) {
		t.Helper()
		if s != nil {
			require.NoError(t, s.Close())
		}
		fs.SetIgnoreSyncs(true)
		require.NoError(t, db.Close())
		fs.ResetToSyncedState()
		fs.SetIgnoreSyncs(false)
		db = openDB(t, fs)
		s = load(t, db, "bank", "empty")
		require.Equal(t, want, s.LastCommitID())
		got, err := getHeight(db, ActiveKey())
		require.NoError(t, err)
		require.Equal(t, active, got)
	}
	block := func() types.CommitID {
		t.Helper()
		set(s, "bank", "a", "4")
		hash := s.WorkingHash()
		require.NotEqual(t, source.Hash, hash)
		id := commit(t, s)
		require.Equal(t, hash, id.Hash)
		return id
	}

	restart(source, 0)
	requireState(t, state{"bank": {"a": "3"}, "empty": {}}, s.kv)

	fs.SetIgnoreSyncs(true) // power fails before the commit reaches the disk
	first := block()
	restart(source, 0)
	require.Equal(t, first, block(), "the replayed block gives the same hash")
	restart(first, 4)

	set(s, "bank", "a", "5")
	second := commit(t, s)
	restart(second, 4)

	require.NoError(t, s.LoadVersion(3), "replaying from the import")
	require.Equal(t, source, s.LastCommitID())
	require.Equal(t, first, block())
	require.NoError(t, s.RollbackToVersion(4))
	restart(first, 4)
	require.NoError(t, s.RollbackToVersion(3))
	restart(source, 0)
	require.Equal(t, first, block())
	restart(first, 4)
	require.NoError(t, s.Close())
	require.NoError(t, db.Close())
}
