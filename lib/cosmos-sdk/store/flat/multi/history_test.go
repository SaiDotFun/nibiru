package multi

import (
	"fmt"
	"io"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func dump(t *testing.T, db *pebble.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	it, err := db.NewIter(nil)
	require.NoError(t, err)
	for it.First(); it.Valid(); it.Next() {
		out[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Close())
	return out
}

// A rolled back database holds the same records as one that never went
// further, so nothing of the undone blocks can surface later.
func TestRollbackLeavesNoTrace(t *testing.T) {
	run := func(blocks int) (*pebble.DB, *Store) {
		db := newDB(t)
		s := load(t, db, "acc", "bank")
		for i := 1; i <= blocks; i++ {
			set(s, "acc", "every", fmt.Sprint(i))
			set(s, "bank", fmt.Sprint("only", i), "x")
			if i > 1 {
				s.kv("bank").Delete([]byte(fmt.Sprint("only", i-1)))
			}
			commit(t, s)
		}
		return db, s
	}
	short, _ := run(2)
	long, s := run(6)
	require.NoError(t, s.RollbackToVersion(2))
	require.Equal(t, dump(t, short), dump(t, long))
}

func TestRollbackClearsAuditCursor(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "bank")
	set(s, "bank", "balance", "1")
	first := commit(t, s)
	require.NoError(t, prune.HoldComparison(db, first.Version))
	set(s, "bank", "balance", "2")
	commit(t, s)
	require.NoError(t, db.Set(prune.AuditCursorKey(), []byte("partial"), pebble.NoSync))

	require.NoError(t, s.RollbackToVersion(first.Version))
	require.Equal(t, first, s.LastCommitID())
	pending, err := prune.PendingComparison(db)
	require.NoError(t, err)
	require.Equal(t, first.Version, pending)
	require.NotContains(t, dump(t, db), string(prune.AuditCursorKey()))
}

// A rollback right after a commit that starts a pruning pass either finds the
// target pruned and changes nothing, or keeps it.
func TestRollbackDuringPruning(t *testing.T) {
	for range 40 {
		s := load(t, newDB(t), "bank")
		s.SetPruning(pruningtypes.NewCustomPruningOptions(2, 10))
		var hashes [][]byte
		block := func(height int) {
			set(s, "bank", "a", fmt.Sprint(height))
			hashes = append(hashes[:height-1], commit(t, s).Hash)
		}
		for height := 1; height <= 10; height++ {
			block(height)
		}
		want := hashes[len(hashes)-1]
		if err := s.RollbackToVersion(5); err != nil {
			require.ErrorIs(t, err, flat.ErrPruned)
			requireState(t, state{"bank": {"a": "10"}}, s.kv)
			require.Equal(t, int64(10), s.LatestVersion())
			continue
		}
		require.Equal(t, hashes[4], s.LastCommitID().Hash)
		requireVersion(t, s, 5, state{"bank": {"a": "5"}})
		for height := 6; height <= 10; height++ {
			block(height)
		}
		require.Equal(t, want, hashes[9])
	}
}

// upgradeRun commits two blocks, an upgrade that renames in a chain, deletes
// and adds, and two more blocks.
type upgradeRun struct {
	n      *flatNode
	hashes [][]byte // by height
	states []state
}

var (
	oldStores   = []string{"a", "b", "gone", "keep"}
	newStores   = []string{"b", "c", "keep", "new"}
	testUpgrade = &types.StoreUpgrades{
		Added:   []string{"new"},
		Deleted: []string{"gone"},
		Renamed: []types.StoreRename{{OldKey: "a", NewKey: "b"}, {OldKey: "b", NewKey: "c"}},
	}
)

func (r *upgradeRun) commit(s *Store, want state) {
	requireState(r.n.t, want, s.kv)
	r.hashes = append(r.hashes, commit(r.n.t, s).Hash)
	r.states = append(r.states, want)
}

// blocks commits every height above the loaded one, up to 5.
func (r *upgradeRun) blocks() {
	t := r.n.t
	mountFor := func(names []string) *Store {
		r.n.stop()
		r.n.Store = mount(t, r.n.db, names...)
		return r.n.Store
	}
	for height := len(r.hashes); height <= 5; height++ {
		value := fmt.Sprint(height)
		switch {
		case height < 3:
			s := mountFor(oldStores)
			require.NoError(t, s.LoadLatestVersion())
			want := state{}
			for _, name := range oldStores {
				set(s, name, "k", name+value)
				want[name] = map[string]string{"k": name + value}
			}
			r.commit(s, want)
		case height == 3:
			s := mountFor(newStores)
			require.NoError(t, s.LoadLatestVersionAndUpgrade(testUpgrade))
			set(s, "new", "n", value)
			r.commit(s, state{"b": {"k": "a2"}, "c": {"k": "b2"}, "keep": {"k": "keep2"}, "new": {"n": value}})
		default:
			s := mountFor(newStores)
			require.NoError(t, s.LoadLatestVersion())
			set(s, "b", "k", value)
			r.commit(s, state{"b": {"k": value}, "c": {"k": "b2"}, "keep": {"k": "keep2"}, "new": {"n": "3"}})
		}
	}
	r.n.stop()
}

// Power fails after each block that a rollback across a store upgrade undoes.
// Every such height opens with the stores it had, and the rollback can be
// finished with the target's stores, without loading first.
func TestPowerLossDuringRollbackOverUpgrade(t *testing.T) {
	for undone := range 5 {
		t.Run(fmt.Sprint(undone), func(t *testing.T) {
			r := &upgradeRun{n: newFlatNode(t), hashes: [][]byte{nil}, states: []state{nil}}
			r.blocks()
			want := r.hashes

			s := mount(t, r.n.db, oldStores...)
			summaries, err := storedSummaries(r.n.db)
			require.NoError(t, err)
			for height := int64(5); height > 5-int64(undone); height-- {
				require.NoError(t, s.rollBackBlock(height, summaries))
			}
			require.NoError(t, s.Close())
			r.n.losePower()

			names, height := newStores, 5-undone
			if height < 3 {
				names = oldStores
			}
			s = load(t, r.n.db, names...)
			require.Equal(t, want[height], s.LastCommitID().Hash)
			requireState(t, r.states[height], s.kv)
			requireScannedHash(t, s)
			require.NoError(t, s.Close())

			s = mount(t, r.n.db, oldStores...)
			require.NoError(t, s.RollbackToVersion(1))
			require.Equal(t, want[1], s.LastCommitID().Hash)
			requireState(t, r.states[1], s.kv)
			require.NoError(t, s.Close())
			r.n.losePower()

			r.hashes, r.states = r.hashes[:2:2], r.states[:2:2]
			r.blocks()
			require.Equal(t, want, r.hashes, "the same blocks give the same hashes")
		})
	}
}

// Replaying an upgrade block from an older height gives its committed hash and
// writes nothing.
func TestReplayOverUpgrade(t *testing.T) {
	r := &upgradeRun{n: newFlatNode(t), hashes: [][]byte{nil}, states: []state{nil}}
	r.blocks()
	before := dump(t, r.n.db)
	s := mount(t, r.n.db, newStores...)
	require.NoError(t, s.LoadVersionAndUpgrade(2, testUpgrade))
	set(s, "new", "n", "3")
	require.Equal(t, r.hashes[3], commit(t, s).Hash)
	set(s, "b", "k", "4")
	require.Equal(t, r.hashes[4], commit(t, s).Hash)
	require.Equal(t, before, dump(t, r.n.db))
}

// A hash asked for in the middle of a block must not be the block's hash.
func TestWriteAfterWorkingHash(t *testing.T) {
	once, twice := load(t, newDB(t), "bank"), load(t, newDB(t), "bank")
	set(twice, "bank", "a", "1")
	early := twice.WorkingHash()
	set(twice, "bank", "a", "2")
	set(once, "bank", "a", "2")
	require.NotEqual(t, early, twice.WorkingHash())
	require.Equal(t, commit(t, once), commit(t, twice))
	requireScannedHash(t, twice)
}

// b was dropped without being deleted, so its records are still on disk. A
// store renamed to b must not inherit them.
func TestRenameToDroppedStore(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "a", "b")
	set(s, "a", "k", "from a")
	set(s, "b", "leftover", "x")
	commit(t, s)
	commit(t, load(t, db, "a"))
	s = mount(t, db, "b")
	require.NoError(t, s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{
		Renamed: []types.StoreRename{{OldKey: "a", NewKey: "b"}},
	}))
	commit(t, s)
	requireState(t, state{"b": {"k": "from a"}}, s.kv)
	requireScannedHash(t, s)
}

// A rollback that meets a damaged reverse record must refuse before its first
// write, not stop halfway.
func TestRollbackRefusesDamagedHistory(t *testing.T) {
	record := flat.HistoryKey("bank", []byte("a"), 3)
	for name, damage := range map[string]func(*pebble.DB) error{
		"missing": func(db *pebble.DB) error { return db.Delete(record, pebble.Sync) },
		"changed": func(db *pebble.DB) error {
			return db.Set(record, flat.EncodeValue(flat.Value{Present: true, Bytes: []byte("9")}), pebble.Sync)
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			s := load(t, db, "bank")
			for i := 1; i <= 5; i++ {
				set(s, "bank", "a", fmt.Sprint(i))
				commit(t, s)
			}
			require.NoError(t, damage(db))
			before := dump(t, db)
			err := s.RollbackToVersion(1)
			require.ErrorIs(t, err, flat.ErrCorrupt)
			latest, _ := getHeight(db, history.LatestKey())
			require.EqualValues(t, 5, latest, "stopped halfway: %v", err)
			require.Equal(t, before, dump(t, db))
		})
	}
}

// The snapshot manager runs on its own goroutine and releases its height when
// it stops, which can be after the node closed the store and the database.
func TestSnapshotAfterClose(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	s := load(t, db, "bank")
	set(s, "bank", "a", "1")
	commit(t, s)
	require.NoError(t, s.Close())
	require.NoError(t, db.Close())
	require.NotPanics(t, func() { s.PruneSnapshotHeight(1) })
	require.NotPanics(t, func() {
		require.Error(t, s.Snapshot(1, protoio.NewDelimitedWriter(io.Discard)))
	})
}

// `nibid export --height` loads the height. Backfill makes heights below the
// import readable, with IAVL's commit info.
func TestLoadBackfilledHeight(t *testing.T) {
	iavl := newIAVLNode(t)
	iavl.block("1")
	iavl.block("2")
	iavl.block("3")
	db := newDB(t)
	iavl.importInto(t, db)
	_, err := Adopt(db, 3, blockTime(3))
	require.NoError(t, err)

	// What backfill writes for height 2.
	info, err := iavl.GetCommitInfo(2)
	require.NoError(t, err)
	value, err := info.Marshal()
	require.NoError(t, err)
	old := flat.EncodeValue(flat.Value{Present: true, Bytes: []byte("2")})
	require.NoError(t, db.Set(flat.HistoryKey("bank", []byte("a"), 3), old, nil))
	require.NoError(t, db.Set(flat.ChangedKey(3, "bank", []byte("a")), nil, nil))
	require.NoError(t, db.Set(history.CommitInfoKey(2), value, nil))
	require.NoError(t, db.Set(flat.MetaKey("backfill/oldest"), encodeHeight(2), nil))

	s := load(t, db, "bank", "empty")
	requireVersion(t, s, 2, state{"bank": {"a": "2"}, "empty": {}})
	require.NoError(t, s.LoadVersion(2))
	requireState(t, state{"bank": {"a": "2"}, "empty": {}}, s.kv)
}
