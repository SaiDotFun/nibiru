package multi

import (
	"io"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	protoio "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/io"
	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// iavlNode is the IAVL store that a node leaves.
type iavlNode struct {
	*rootmulti.Store
	keys map[string]*types.KVStoreKey
}

func newIAVLNode(t *testing.T) iavlNode {
	t.Helper()
	n := iavlNode{rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger()), map[string]*types.KVStoreKey{}}
	for _, name := range []string{"bank", "empty"} {
		n.keys[name] = types.NewKVStoreKey(name)
		n.MountStoreWithDB(n.keys[name], types.StoreTypeIAVL, nil)
	}
	require.NoError(t, n.LoadLatestVersion())
	return n
}

func (n iavlNode) block(value string) types.CommitID {
	n.GetCommitKVStore(n.keys["bank"]).Set([]byte("a"), []byte(value))
	return n.Commit()
}

// importInto writes the latest height to db as flat/migrate/live leaves it.
func (n iavlNode) importInto(t *testing.T, db *pebble.DB) {
	t.Helper()
	batch := db.NewBatch()
	defer batch.Close()
	for name, key := range n.keys {
		builder := lthash.NewBuilder(name)
		it := n.GetCommitKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			require.NoError(t, batch.Set(flat.LiveKey(name, it.Key()), it.Value(), nil))
			require.NoError(t, builder.Add(it.Key(), it.Value()))
		}
		require.NoError(t, it.Close())
		sum := builder.Summary()
		require.NoError(t, batch.Set(flat.SummaryKey(name), sum[:], nil))
	}
	height := n.LastCommitID().Version
	info, err := n.GetCommitInfo(height)
	require.NoError(t, err)
	value, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, batch.Set(SourceKey(), value, nil))
	require.NoError(t, batch.Set(flat.MetaKey("backfill/oldest"), encodeHeight(height), nil))
	require.NoError(t, batch.Commit(pebble.Sync))
}

// flatNode runs on a disk that can lose power.
type flatNode struct {
	*Store
	t  *testing.T
	fs *vfs.MemFS
	db *pebble.DB
}

func newFlatNode(t *testing.T) *flatNode {
	fs := vfs.NewStrictMem()
	// The parent directory entry must survive a power loss too.
	require.NoError(t, fs.MkdirAll("application.db", 0o755))
	root, err := fs.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	n := &flatNode{t: t, fs: fs, db: openDB(t, fs)}
	t.Cleanup(func() {
		n.stop()
		require.NoError(t, n.db.Close())
	})
	return n
}

func (n *flatNode) stop() {
	if n.Store != nil {
		require.NoError(n.t, n.Store.Close())
		n.Store = nil
	}
}

// losePower stops the node and drops everything that was not synced, or that
// was written after freeze.
func (n *flatNode) losePower() {
	n.stop()
	n.freeze()
	require.NoError(n.t, n.db.Close())
	n.fs.ResetToSyncedState()
	n.fs.SetIgnoreSyncs(false)
	n.db = openDB(n.t, n.fs)
}

func (n *flatNode) freeze() { n.fs.SetIgnoreSyncs(true) }

// restart loses power and checks the commit ID that consensus sees next.
func (n *flatNode) restart(want types.CommitID, active int64) {
	n.t.Helper()
	n.losePower()
	n.Store = load(n.t, n.db, "bank", "empty")
	require.Equal(n.t, want, n.LastCommitID())
	got, err := getHeight(n.db, ActiveKey())
	require.NoError(n.t, err)
	require.Equal(n.t, active, got)
}

func (n *flatNode) block(value string) types.CommitID {
	n.t.Helper()
	set(n.Store, "bank", "a", value)
	return commit(n.t, n.Store)
}

// TestHandoff loses power before and after the first flat commit. Until that
// commit is on disk, the node must report the IAVL hash, which the header at
// height 4 carries.
func TestHandoff(t *testing.T) {
	iavl := newIAVLNode(t)
	iavl.block("1")
	iavl.block("2")
	source := iavl.block("3")
	n := newFlatNode(t)
	iavl.importInto(t, n.db)
	_, err := Adopt(n.db, 2, blockTime(2))
	require.ErrorContains(t, err, "the import has height 3")
	adopted, err := Adopt(n.db, 3, blockTime(3))
	require.NoError(t, err)
	require.NotEqual(t, source, adopted)

	n.restart(source, 0)
	requireState(t, state{"bank": {"a": "3"}, "empty": {}}, n.kv)

	n.freeze() // power fails before the commit reaches the disk
	first := n.block("4")
	n.restart(source, 0)
	require.Equal(t, first, n.block("4"), "the replayed block gives the same hash")
	n.restart(first, 4)

	second := n.block("5")
	n.restart(second, 4)

	require.NoError(t, n.LoadVersion(3), "replaying from the import")
	require.Equal(t, source, n.LastCommitID())
	require.Equal(t, first, n.block("4"))
	require.NoError(t, n.RollbackToVersion(4))
	n.restart(first, 4)
	require.NoError(t, n.RollbackToVersion(3))
	n.restart(source, 0)
	require.Equal(t, first, n.block("4"))
	n.restart(first, 4)

	discard := protoio.NewDelimitedWriter(io.Discard)
	require.ErrorContains(t, n.Snapshot(3, discard), "committed on IAVL")
	require.NoError(t, n.Snapshot(4, discard))
}

// TestHandoffAfterFollowing switches a copy that kept up with IAVL past its
// import, as in a live switch, and loses power before and after HandOff.
func TestHandoffAfterFollowing(t *testing.T) {
	iavl := newIAVLNode(t)
	iavl.block("1")
	n := newFlatNode(t)
	iavl.importInto(t, n.db)
	_, err := Adopt(n.db, 1, blockTime(1))
	require.NoError(t, err)
	n.restart(iavl.LastCommitID(), 0)
	iavl.block("2")
	n.block("2")
	last := iavl.block("3")
	copied := n.block("3")
	require.NotEqual(t, last, copied)
	n.restart(copied, 2) // not handed off yet
	n.stop()

	info := func(height int64) *types.CommitInfo {
		info, err := iavl.GetCommitInfo(height)
		require.NoError(t, err)
		return info
	}
	require.ErrorContains(t, HandOff(n.db, info(2)), "the copy is at height 3, IAVL at 2")
	other := info(3)
	other.StoreInfos = other.StoreInfos[:1]
	require.ErrorContains(t, HandOff(n.db, other), "IAVL has")
	n.restart(copied, 2) // refusing changes nothing
	n.stop()

	n.freeze()
	require.NoError(t, HandOff(n.db, info(3)))
	n.restart(copied, 2)
	n.stop()
	require.NoError(t, HandOff(n.db, info(3)))
	require.NoError(t, HandOff(n.db, info(3)), "repeated after a crash")
	n.restart(last, 0)

	first := n.block("4")
	n.restart(first, 4)
	require.NoError(t, n.LoadVersion(2), "replaying a block that IAVL committed")
	set(n.Store, "bank", "a", "3")
	require.Equal(t, last, n.Commit())
	require.Equal(t, first, n.block("4"))

	require.ErrorContains(t, n.RollbackToVersion(2), "committed on IAVL")
	require.NoError(t, n.RollbackToVersion(3))
	n.restart(last, 0)
	require.ErrorContains(t, n.Snapshot(2, protoio.NewDelimitedWriter(io.Discard)), "committed on IAVL")

	require.ErrorContains(t, HandOff(newDB(t), info(3)), "the copy is at height 0")
}

// TestExportBelowImport loads a height that the backfill added, as the export
// command does. Its commit info has IAVL hashes.
func TestExportBelowImport(t *testing.T) {
	iavl := newIAVLNode(t)
	iavl.block("1")
	n := newFlatNode(t)
	iavl.importInto(t, n.db)
	_, err := Adopt(n.db, 1, blockTime(1))
	require.NoError(t, err)
	n.Store = load(t, n.db, "bank", "empty")
	n.block("2")
	iavl.block("2")
	n.block("3")
	iavl.block("3")
	n.stop()
	// The backfill copies IAVL's commit info of a height below the source.
	info, err := iavl.GetCommitInfo(3)
	require.NoError(t, err)
	require.NoError(t, HandOff(n.db, info))
	info, err = iavl.GetCommitInfo(2)
	require.NoError(t, err)
	value, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, n.db.Set(history.CommitInfoKey(2), value, nil))
	n.Store = load(t, n.db, "bank", "empty")
	n.block("4")

	require.NoError(t, n.LoadVersion(2))
	requireState(t, state{"bank": {"a": "2"}, "empty": {}}, n.kv)
	require.Equal(t, info.CommitID(), n.LastCommitID())
	require.NoError(t, n.LoadVersion(1))
	set(n.Store, "bank", "a", "2")
	require.PanicsWithError(t, "replay height 2: blocks up to 3 were committed on IAVL "+
		"and may have no flat hash to compare with", func() { n.Commit() })

	// Damage is still found, at the last height with flat hashes.
	var sum lthash.Summary
	require.NoError(t, n.db.Set(flat.SummaryKey("bank"), sum[:], nil))
	require.ErrorIs(t, n.LoadVersion(2), flat.ErrCorrupt)
}
