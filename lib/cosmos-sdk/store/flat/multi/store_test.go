package multi

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cache"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/kv"
)

func openDB(t testing.TB, fs vfs.FS) *pebble.DB {
	t.Helper()
	db, err := pebble.Open("application.db", &pebble.Options{FS: fs})
	require.NoError(t, err)
	return db
}

func newDB(t testing.TB) *pebble.DB {
	db := openDB(t, vfs.NewMem())
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

// mount returns an unloaded Store with persistent stores of the given names.
func mount(t testing.TB, db *pebble.DB, names ...string) *Store {
	t.Helper()
	s := NewStore(db, log.NewNopLogger())
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for _, name := range names {
		s.MountStoreWithDB(types.NewKVStoreKey(name), types.StoreTypeIAVL, nil)
	}
	return s
}

func load(t testing.TB, db *pebble.DB, names ...string) *Store {
	t.Helper()
	s := mount(t, db, names...)
	require.NoError(t, s.LoadLatestVersion())
	return s
}

func (s *Store) kv(name string) types.KVStore { return s.GetKVStore(s.keysByName[name]) }

func set(s *Store, store, key, value string) { s.kv(store).Set([]byte(key), []byte(value)) }

// commit checks that WorkingHash is stable and equal to the committed hash.
func commit(t testing.TB, s *Store) types.CommitID {
	t.Helper()
	before := s.LastCommitID()
	working := s.WorkingHash()
	require.Equal(t, working, s.WorkingHash())
	require.Equal(t, before, s.LastCommitID(), "WorkingHash must not commit")
	version := s.nextVersion()
	s.SetCommitHeader(cmtproto.Header{Height: version, Time: blockTime(version)})
	id := s.Commit()
	require.Equal(t, working, id.Hash)
	require.Equal(t, version, id.Version)
	require.Equal(t, id, s.LastCommitID())
	return id
}

func blockTime(height int64) time.Time { return time.Unix(1_700_000_000+height, 0).UTC() }

// state is the model: store -> key -> value.
type state map[string]map[string]string

func (m state) clone() state {
	out := state{}
	for name, records := range m {
		out[name] = maps.Clone(records)
	}
	return out
}

// requireState compares both scan directions and point reads with the model.
func requireState(t testing.TB, want state, stores func(name string) types.KVStore) {
	t.Helper()
	for name, records := range want {
		store := stores(name)
		keys := slices.Sorted(maps.Keys(records))
		it := store.Iterator(nil, nil)
		for _, key := range keys {
			require.True(t, it.Valid(), "%s/%x is missing", name, key)
			require.Equal(t, key, string(it.Key()))
			require.Equal(t, records[key], string(it.Value()))
			require.Equal(t, records[key], string(store.Get([]byte(key))))
			require.True(t, store.Has([]byte(key)))
			it.Next()
		}
		require.False(t, it.Valid(), "%s has extra records", name)
		require.NoError(t, it.Close())
		it = store.ReverseIterator(nil, nil)
		for _, key := range slices.Backward(keys) {
			require.Equal(t, key, string(it.Key()))
			it.Next()
		}
		require.False(t, it.Valid())
		require.NoError(t, it.Close())
		require.Nil(t, store.Get([]byte("never written")))
	}
}

func requireVersion(t testing.TB, s *Store, version int64, want state) {
	t.Helper()
	branch, err := s.CacheMultiStoreWithVersion(version)
	require.NoError(t, err)
	requireState(t, want, func(name string) types.KVStore {
		return branch.GetKVStore(s.keysByName[name])
	})
}

// requireScannedHash recomputes the app hash from the live records alone.
func requireScannedHash(t testing.TB, s *Store) {
	t.Helper()
	id := s.LastCommitID()
	r, err := history.NewReader(s.db, id.Version)
	require.NoError(t, err)
	defer r.Close()
	summaries := map[string]lthash.Summary{}
	for _, name := range s.persistentNames() {
		summaries[name], err = lthash.Scan(r, name)
		require.NoError(t, err)
	}
	info := newCommitInfo(id.Version, s.persistentNames(), summaries)
	committed, err := s.GetCommitInfo(id.Version)
	require.NoError(t, err)
	require.Equal(t, info.Hash(), committed.Hash())
}

// randomBlock writes through a branch, as the SDK does, and drops some branches.
func randomBlock(rng *rand.Rand, s *Store, model state) {
	for range rng.Intn(4) {
		branch, after := s.CacheMultiStore(), model.clone()
		for range rng.Intn(12) {
			name := []string{"acc", "bank", "evm"}[rng.Intn(3)]
			key := string([]byte{"\x00\x01a\xff"[rng.Intn(4)], "\x00\x01b\xff"[rng.Intn(4)]})
			store := branch.GetKVStore(s.keysByName[name])
			if rng.Intn(3) == 0 {
				store.Delete([]byte(key))
				delete(after[name], key)
			} else {
				value := []string{"", "x", "yy"}[rng.Intn(3)]
				store.Set([]byte(key), []byte(value))
				after[name][key] = value
			}
		}
		if rng.Intn(4) > 0 {
			branch.Write()
			maps.Copy(model, after)
		}
	}
}

// TestModel commits random blocks and compares live state, every past height,
// hashes, restarts, replays from an old height and rollbacks with a map model.
func TestModel(t *testing.T) {
	names := []string{"acc", "bank", "evm"}
	for seed := range int64(15) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			fs := vfs.NewStrictMem()
			// The parent directory entry must survive a power loss too.
			require.NoError(t, fs.MkdirAll("application.db", 0o755))
			root, err := fs.OpenDir("/")
			require.NoError(t, err)
			require.NoError(t, root.Sync())
			db := openDB(t, fs)
			defer func() { _ = db.Close() }()
			s := load(t, db, names...)

			states := []state{{"acc": {}, "bank": {}, "evm": {}}}
			hashes := [][]byte{nil}
			for step := 0; step < 40; step++ {
				tip := int64(len(states) - 1)
				switch action := rng.Intn(10); {
				case action == 0: // power loss with an uncommitted block
					randomBlock(rng, s, states[tip].clone())
					s.WorkingHash()
					require.NoError(t, s.Close())
					fs.SetIgnoreSyncs(true)
					_ = db.Close()
					fs.ResetToSyncedState()
					fs.SetIgnoreSyncs(false)
					db = openDB(t, fs)
					s = load(t, db, names...)
				case action == 1 && tip > 1:
					target := 1 + rng.Int63n(tip)
					require.NoError(t, s.RollbackToVersion(target))
					states, hashes = states[:target+1], hashes[:target+1]
				case action == 2 && tip > 1: // reopen an old height and replay
					from := 1 + rng.Int63n(tip-1)
					old := mount(t, db, names...)
					require.NoError(t, old.LoadVersion(from))
					requireState(t, states[from], old.kv)
					for height := from + 1; height <= tip; height++ {
						for name, records := range states[height] {
							for key := range states[height-1][name] {
								old.kv(name).Delete([]byte(key))
							}
							for key, value := range records {
								set(old, name, key, value)
							}
						}
						require.Equal(t, hashes[height], commit(t, old).Hash)
					}
				default:
					next := states[tip].clone()
					randomBlock(rng, s, next)
					requireState(t, next, s.kv)
					states = append(states, next)
					hashes = append(hashes, commit(t, s).Hash)
				}
				tip = int64(len(states) - 1)
				require.Equal(t, tip, s.LatestVersion())
				requireState(t, states[tip], s.kv)
				if tip == 0 {
					continue
				}
				require.Equal(t, hashes[tip], s.LastCommitID().Hash)
				requireScannedHash(t, s)
				for height := int64(1); height <= tip; height++ {
					requireVersion(t, s, height, states[height])
					info, err := s.GetCommitInfo(height)
					require.NoError(t, err)
					require.Equal(t, hashes[height], info.Hash())
					require.Equal(t, blockTime(height), info.Timestamp)
				}
				_, err := s.CacheMultiStoreWithVersion(tip + 1)
				require.ErrorIs(t, err, flat.ErrFutureHeight)
			}
		})
	}
}

func TestReplayRejectsDifferentBlock(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "bank")
	for _, value := range []string{"1", "2", "3"} {
		set(s, "bank", "a", value)
		commit(t, s)
	}
	old := mount(t, db, "bank")
	require.NoError(t, old.LoadVersion(1))
	set(old, "bank", "a", "not 2")
	require.Panics(t, func() { old.Commit() })
	require.Equal(t, s.LastCommitID(), load(t, db, "bank").LastCommitID())
}

func TestUpgradeAddDeleteRename(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "a", "b", "gone", "keep")
	for _, name := range []string{"a", "b", "gone", "keep"} {
		set(s, name, "k", "from "+name)
	}
	commit(t, s)
	before := s.LastCommitID()

	// The renames form a chain, so their order must not matter.
	upgrades := &types.StoreUpgrades{
		Added:   []string{"new"},
		Deleted: []string{"gone"},
		Renamed: []types.StoreRename{{OldKey: "a", NewKey: "b"}, {OldKey: "b", NewKey: "c"}},
	}
	mounts := []string{"b", "c", "gone", "keep", "new"}
	want := state{"b": {"k": "from a"}, "c": {"k": "from b"}, "keep": {"k": "from keep"}, "new": {"n": "1"}}

	require.ErrorContains(t, mount(t, db, mounts...).LoadLatestVersion(), "StoreUpgrades")

	var hashes [][]byte
	for range 2 { // the first process stops before its commit
		s = mount(t, db, mounts...)
		require.Equal(t, before.Version, s.LastCommitID().Version, "known before the load")
		require.NoError(t, s.LoadLatestVersionAndUpgrade(upgrades))
		require.Equal(t, before, s.LastCommitID())
		set(s, "new", "n", "1")
		requireState(t, want, s.kv)
		hashes = append(hashes, s.WorkingHash())
	}
	require.Equal(t, hashes[0], hashes[1])
	gone := s.keysByName["gone"]
	require.Equal(t, hashes[0], commit(t, s).Hash)
	require.Panics(t, func() { s.GetKVStore(gone) })
	info, err := s.GetCommitInfo(2)
	require.NoError(t, err)
	require.Len(t, info.StoreInfos, 4)

	s = load(t, db, "b", "c", "keep", "new")
	requireState(t, want, s.kv)
	requireScannedHash(t, s)
	requireVersion(t, s, 1, state{"b": {"k": "from b"}, "c": {}, "keep": {"k": "from keep"}, "new": {}})

	// Rolling back across the upgrade brings the old stores back.
	require.ErrorContains(t, s.RollbackToVersion(1), "store layout mismatch")
	require.Equal(t, int64(2), load(t, db, "b", "c", "keep", "new").LatestVersion())
	s = mount(t, db, "a", "b", "gone", "keep")
	require.NoError(t, s.RollbackToVersion(1))
	require.Equal(t, before, s.LastCommitID())
	requireState(t, state{"a": {"k": "from a"}, "gone": {"k": "from gone"}}, s.kv)
	requireScannedHash(t, s)
}

func TestUpgradeEdgeCases(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "a", "b")
	set(s, "b", "k", "v")
	commit(t, s)

	s = mount(t, db, "a", "c")
	err := s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{
		Renamed: []types.StoreRename{{OldKey: "typo", NewKey: "c"}},
	})
	require.ErrorContains(t, err, "typo")

	// A rename must not lose or hide records.
	for want, renames := range map[string][]types.StoreRename{
		"cannot rename store a to b: that store has records": {{OldKey: "a", NewKey: "b"}},
		"cannot rename store b to c: that store has records": {
			{OldKey: "a", NewKey: "c"}, {OldKey: "b", NewKey: "c"},
		},
		"cannot rename store b to d: that store is not mounted": {{OldKey: "b", NewKey: "d"}},
	} {
		s = mount(t, db, "a", "b", "c")
		err = s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{"c"}, Renamed: renames})
		require.EqualError(t, err, "upgrade stores at height 1: "+want)
	}

	// b is dropped without being deleted, then added again: it starts empty.
	s = load(t, db, "a")
	commit(t, s)
	s = mount(t, db, "a", "b")
	require.NoError(t, s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{"b"}}))
	requireState(t, state{"a": {}, "b": {}}, s.kv)
	commit(t, s)
	requireScannedHash(t, s)

	// A deleted store does not have to be mounted.
	s = load(t, db, "a", "b")
	set(s, "b", "k", "v")
	commit(t, s)
	s = mount(t, db, "a")
	require.NoError(t, s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Deleted: []string{"b"}}))
	commit(t, s)
	r, err := history.NewReader(db, s.LatestVersion())
	require.NoError(t, err)
	defer r.Close()
	sum, err := lthash.Scan(r, "b")
	require.NoError(t, err)
	require.Equal(t, lthash.Summary{}, sum)
}

func TestDeletedStoreCanBeAddedAgain(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "a", "b")
	set(s, "b", "old", "1")
	first := commit(t, s)

	s = mount(t, db, "a", "b")
	require.NoError(t, s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Deleted: []string{"b"}}))
	commit(t, s)
	s = load(t, db, "a")
	commit(t, s)

	s = mount(t, db, "a", "b")
	require.NoError(t, s.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{"b"}}))
	requireState(t, state{"b": {}}, s.kv)
	set(s, "b", "new", "2")
	commit(t, s)

	s = load(t, db, "a", "b")
	requireState(t, state{"a": {}, "b": {"new": "2"}}, s.kv)
	requireScannedHash(t, s)
	requireVersion(t, s, 1, state{"b": {"old": "1"}})
	requireVersion(t, s, 3, state{"b": {}})

	require.Error(t, s.RollbackToVersion(2), "height 2 has no store b")
	s = load(t, db, "a")
	require.ErrorContains(t, s.RollbackToVersion(1), `missing persistent store "b"`)
	s = load(t, db, "a", "b")
	require.NoError(t, s.RollbackToVersion(1))
	require.Equal(t, first, s.LastCommitID())
	requireState(t, state{"a": {}, "b": {"old": "1"}}, s.kv)
}

func TestCloseReleasesReaders(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	s := load(t, db, "bank")
	bank := s.keysByName["bank"]
	set(s, "bank", "a", "1")
	commit(t, s)
	past, err := s.CacheMultiStoreWithVersion(1)
	require.NoError(t, err)
	working := s.CacheMultiStore()

	require.NoError(t, s.Close())
	require.NoError(t, s.Close(), "closing twice is harmless")
	require.NoError(t, db.Close(), "no snapshot is left open")
	for _, branch := range []types.CacheMultiStore{past, working} {
		store := branch.GetKVStore(bank)
		require.PanicsWithError(t, errClosed.Error(), func() { store.Get([]byte("a")) })
		require.PanicsWithError(t, errClosed.Error(), func() { store.Iterator(nil, nil) })
	}
	_, err = s.CacheMultiStoreWithVersion(1)
	require.ErrorIs(t, err, errClosed)
}

// The app's upgrade check and the rollback command find these methods with the
// same type assertions on types.CommitMultiStore.
func TestStoreLayout(t *testing.T) {
	db := newDB(t)
	commit(t, load(t, db, "a", "b"))
	open := func(names ...string) types.CommitMultiStore {
		s := mount(t, db, names...)
		s.MountStoreWithDB(types.NewTransientStoreKey("transient"), types.StoreTypeTransient, nil)
		s.MountStoreWithDB(types.NewMemoryStoreKey("memory"), types.StoreTypeMemory, nil)
		return s
	}
	check := func(s types.CommitMultiStore, height int64) error {
		return s.(interface{ CheckStoreLayout(int64) error }).CheckStoreLayout(height)
	}

	s := open("a", "b")
	keys := s.(interface {
		StoreKeysByName() map[string]types.StoreKey
	}).StoreKeysByName()
	require.Len(t, keys, 4)
	require.Equal(t, "a", keys["a"].Name())
	require.Nil(t, keys["c"])
	require.NoError(t, check(s, 1), "before loading, without transient and memory stores")
	require.NoError(t, s.LoadLatestVersion())
	require.NoError(t, check(s, 1))
	require.ErrorContains(t, check(s, 2), "no commit info found")
	require.ErrorContains(t, check(open("a"), 1), `missing persistent store "b"`)
	require.ErrorContains(t, check(open("a", "b", "c"), 1), "1 extra persistent stores")
}

func TestTransientAndMemoryStores(t *testing.T) {
	s := mount(t, newDB(t), "bank")
	trans, memory := types.NewTransientStoreKey("trans"), types.NewMemoryStoreKey("mem")
	s.MountStoreWithDB(trans, types.StoreTypeTransient, nil)
	s.MountStoreWithDB(memory, types.StoreTypeMemory, nil)
	require.NoError(t, s.LoadLatestVersion())
	set(s, "bank", "a", "1")
	hash := s.WorkingHash()
	set(s, "trans", "a", "1")
	set(s, "mem", "a", "1")
	require.Equal(t, hash, s.WorkingHash())
	commit(t, s)
	require.Nil(t, s.GetKVStore(trans).Get([]byte("a")))
	require.Equal(t, "1", string(s.GetKVStore(memory).Get([]byte("a"))))
	branch, err := s.CacheMultiStoreWithVersion(1)
	require.NoError(t, err)
	require.Equal(t, "1", string(branch.GetKVStore(memory).Get([]byte("a"))))
}

func TestMountRejects(t *testing.T) {
	s := mount(t, newDB(t), "bank")
	require.Panics(t, func() { s.MountStoreWithDB(nil, types.StoreTypeIAVL, nil) })
	require.Panics(t, func() { s.MountStoreWithDB(types.NewKVStoreKey("bank"), types.StoreTypeIAVL, nil) })
	require.Panics(t, func() { s.MountStoreWithDB(types.NewKVStoreKey("t"), types.StoreTypeTransient, nil) })
	require.Panics(t, func() { s.MountStoreWithDB(types.NewKVStoreKey("d"), types.StoreTypeDB, nil) })
}

func TestInitialVersion(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "bank")
	require.NoError(t, s.SetInitialVersion(50))
	set(s, "bank", "a", "1")
	require.Equal(t, int64(50), commit(t, s).Version)
	require.Equal(t, int64(51), commit(t, s).Version, "an empty block commits too")
	_, err := s.CacheMultiStoreWithVersion(7)
	require.ErrorIs(t, err, flat.ErrPruned, "height 7 never existed")
	require.ErrorContains(t, err, "flat: height is outside retained history")
	require.ErrorIs(t, s.RollbackToVersion(49), flat.ErrPruned)
	require.ErrorIs(t, mount(t, db, "bank").LoadVersion(0), flat.ErrPruned)
	require.Equal(t, int64(51), load(t, db, "bank").LatestVersion())
}

func TestDamagedSummaryFailsLoad(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "bank")
	set(s, "bank", "a", "1")
	commit(t, s)
	require.NoError(t, db.Delete(flat.SummaryKey("bank"), pebble.Sync))
	require.ErrorIs(t, mount(t, db, "bank").LoadLatestVersion(), flat.ErrCorrupt)
}

func TestAdopt(t *testing.T) {
	db := newDB(t)
	_, err := Adopt(db, 100, blockTime(100))
	require.Error(t, err, "nothing was imported")

	// What an import leaves behind: live records, summaries, coverage.
	want := state{"acc": {}, "bank": {"a": "1", "b": ""}}
	for name, records := range want {
		var sum lthash.Summary
		for key, value := range records {
			sum.Add(name, []byte(key), []byte(value))
			require.NoError(t, db.Set(flat.LiveKey(name, []byte(key)), []byte(value), nil))
		}
		require.NoError(t, db.Set(flat.SummaryKey(name), sum[:], nil))
	}
	require.NoError(t, db.Set(flat.MetaKey("backfill/oldest"), encodeHeight(100), nil))
	require.ErrorContains(t, mount(t, db, "acc", "bank").LoadLatestVersion(), "finish the import")

	_, err = Adopt(db, 100, blockTime(100))
	require.ErrorContains(t, err, "no import")
	source := types.CommitInfo{Version: 100, StoreInfos: []types.StoreInfo{
		{Name: "acc", CommitId: types.CommitID{Version: 100, Hash: []byte("iavl acc")}},
		{Name: "bank", CommitId: types.CommitID{Version: 100, Hash: []byte("iavl bank")}},
	}}
	value, err := source.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(SourceKey(), value, nil))
	_, err = Adopt(db, 100, blockTime(100))
	require.NoError(t, err)
	_, err = Adopt(db, 100, blockTime(100))
	require.Error(t, err, "already adopted")

	s := load(t, db, "acc", "bank")
	require.Equal(t, source.CommitID(), s.LastCommitID())
	requireState(t, want, s.kv)
	set(s, "acc", "x", "2")
	require.Equal(t, int64(101), commit(t, s).Version)
	requireVersion(t, s, 100, want)
	_, err = s.CacheMultiStoreWithVersion(99)
	require.ErrorIs(t, err, flat.ErrPruned)

	// A backfilled height is readable, but its app hash came from IAVL, so the
	// flat store cannot roll back to it. It must not undo any block.
	old := types.CommitInfo{Version: 99, StoreInfos: []types.StoreInfo{
		{Name: "bank", CommitId: types.CommitID{Version: 99, Hash: []byte("iavl root")}},
	}}
	value, err = old.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(history.CommitInfoKey(99), value, nil))
	require.NoError(t, db.Set(flat.MetaKey("backfill/oldest"), encodeHeight(99), nil))
	requireVersion(t, s, 99, want)
	require.ErrorContains(t, s.RollbackToVersion(99), "committed on IAVL")
	require.Equal(t, int64(101), load(t, db, "acc", "bank").LatestVersion())
	require.NoError(t, s.RollbackToVersion(100))
	require.Equal(t, source.CommitID(), s.LastCommitID())
	requireScannedHash(t, s)
}

func TestPruningKeepsHashAndRecentHeights(t *testing.T) {
	kept, pruned := load(t, newDB(t), "bank"), load(t, newDB(t), "bank")
	pruned.SetPruning(pruningtypes.NewCustomPruningOptions(5, 10))
	pruned.SetSnapshotInterval(20)
	states := []state{{"bank": {}}}
	// commitTo ends at a pruning interval and waits for the background pass.
	commitTo := func(height, oldest int64) {
		t.Helper()
		for i := int64(len(states)); i <= height; i++ {
			next := states[i-1].clone()
			next["bank"][fmt.Sprint("k", i%7)] = fmt.Sprint(i)
			states = append(states, next)
			for _, s := range []*Store{kept, pruned} {
				set(s, "bank", fmt.Sprint("k", i%7), fmt.Sprint(i))
			}
			require.Equal(t, commit(t, kept), commit(t, pruned))
		}
		require.Eventually(t, func() bool {
			coverage, err := history.ReadCoverage(pruned.db)
			return err == nil && coverage.Oldest == oldest
		}, 10*time.Second, time.Millisecond)
		for i := oldest; i <= height; i++ {
			requireVersion(t, pruned, i, states[i])
		}
		_, err := pruned.CacheMultiStoreWithVersion(oldest - 1)
		require.ErrorIs(t, err, flat.ErrPruned)
	}
	commitTo(10, 5)
	commitTo(30, 20) // the snapshot at height 20 is still running
	pruned.PruneSnapshotHeight(20)
	commitTo(40, 35)
	require.ErrorIs(t, pruned.RollbackToVersion(34), flat.ErrPruned)
	require.NoError(t, pruned.RollbackToVersion(35))
	requireState(t, states[35], pruned.kv)

	// The prune command, on the store that kept everything.
	require.NoError(t, kept.PruneStores(false, []int64{1, 2, 3, 30}))
	_, err := kept.CacheMultiStoreWithVersion(30)
	require.ErrorIs(t, err, flat.ErrPruned)
	requireVersion(t, kept, 31, states[31])
	require.NoError(t, kept.PruneStores(false, []int64{1000}))
	requireVersion(t, kept, 40, states[40])
}

func TestQuery(t *testing.T) {
	s := load(t, newDB(t), "bank")
	set(s, "bank", "a1", "old")
	set(s, "bank", "a2", "x")
	set(s, "bank", "b", "x")
	commit(t, s)
	set(s, "bank", "a1", "new")
	commit(t, s)
	set(s, "bank", "a1", "uncommitted")

	openReaders := func() int {
		s.readers.mu.Lock()
		defer s.readers.mu.Unlock()
		return len(s.readers.open)
	}
	before := openReaders()
	res := s.Query(abci.RequestQuery{Path: "/bank/key", Data: []byte("a1")})
	require.Equal(t, "new", string(res.Value))
	require.Equal(t, int64(2), res.Height)
	res = s.Query(abci.RequestQuery{Path: "/bank/key", Data: []byte("a1"), Height: 1})
	require.Equal(t, "old", string(res.Value))
	res = s.Query(abci.RequestQuery{Path: "/bank/subspace", Data: []byte("a")})
	var pairs kv.Pairs
	require.NoError(t, pairs.Unmarshal(res.Value))
	require.Len(t, pairs.Pairs, 2)

	require.LessOrEqual(t, openReaders(), before, "queries release their snapshots")
	// The RPC client distinguishes unavailable proofs from other query errors.
	proof := s.Query(abci.RequestQuery{Path: "/bank/key", Data: []byte("a"), Prove: true})
	require.True(t, proof.IsErr())
	require.Contains(t, proof.Log, "the flat store has no proofs")
	for _, req := range []abci.RequestQuery{
		{Path: "bank/key", Data: []byte("a")},
		{Path: "/bank", Data: []byte("a")},
		{Path: "/bank/other", Data: []byte("a")},
		{Path: "/none/key", Data: []byte("a")},
		{Path: "/bank/key"},
		{Path: "/bank/key", Data: []byte("a"), Height: 3},
	} {
		require.True(t, s.Query(req).IsErr(), "%+v", req)
	}
}

type recorder struct{ writes []string }

func (r *recorder) OnWrite(key types.StoreKey, k, v []byte, del bool) error {
	r.writes = append(r.writes, fmt.Sprintf("%s/%s=%s %t", key.Name(), k, v, del))
	return nil
}

func TestListenersAndTracing(t *testing.T) {
	s := load(t, newDB(t), "acc", "bank")
	bank, rec, trace := s.keysByName["bank"], &recorder{}, &bytes.Buffer{}
	s.AddListeners(bank, []types.WriteListener{rec})
	require.True(t, s.ListeningEnabled(bank))
	require.False(t, s.ListeningEnabled(s.keysByName["acc"]))
	s.SetTracer(trace)
	s.SetTracingContext(types.TraceContext{"blockHeight": 1})

	branch := s.CacheMultiStore()
	branch.GetKVStore(bank).Set([]byte("a"), []byte("1"))
	branch.GetKVStore(s.keysByName["acc"]).Set([]byte("a"), []byte("1"))
	require.Empty(t, rec.writes)
	branch.Write()
	s.kv("bank").Delete([]byte("a"))
	commit(t, s)
	require.Equal(t, []string{"bank/a=1 false", "bank/a= true"}, rec.writes)
	require.Contains(t, trace.String(), `"blockHeight":1`)
	require.Contains(t, trace.String(), `"store_name":"bank"`)
}

func TestInterBlockCache(t *testing.T) {
	db := newDB(t)
	s := mount(t, db, "bank")
	s.SetInterBlockCache(cache.NewCommitKVStoreCacheManager(100))
	require.NoError(t, s.LoadLatestVersion())
	for _, value := range []string{"1", "2", "3"} {
		set(s, "bank", "a", value)
		commit(t, s)
		require.Equal(t, value, string(s.kv("bank").Get([]byte("a"))))
	}
	requireVersion(t, s, 1, state{"bank": {"a": "1"}})
	require.NoError(t, s.RollbackToVersion(1))
	require.Equal(t, "1", string(s.kv("bank").Get([]byte("a"))), "the cache was reset")
}

// Readers run while blocks commit and history is pruned, as queries do on a
// node. Run with -race.
func TestConcurrentQueries(t *testing.T) {
	s := load(t, newDB(t), "bank")
	s.SetPruning(pruningtypes.NewCustomPruningOptions(20, 10))
	bank := s.keysByName["bank"]
	set(s, "bank", "a", "1")
	set(s, "bank", "b", "1")
	commit(t, s)

	read := func() error {
		height := s.LatestVersion()
		branch, err := s.CacheMultiStoreWithVersion(height)
		if err != nil {
			return err
		}
		a := branch.GetKVStore(bank).Get([]byte("a"))
		b := branch.GetKVStore(bank).Get([]byte("b"))
		if string(a) != fmt.Sprint(height) || !bytes.Equal(a, b) {
			return fmt.Errorf("height %d read %s and %s", height, a, b)
		}
		s.CacheMultiStore().GetKVStore(bank).Get([]byte("a"))
		return nil
	}
	const readers, wantReads = 4, 200
	var (
		wg    sync.WaitGroup
		reads atomic.Int64
		done  = make(chan struct{})
		errs  = make(chan error, readers)
	)
	// A failed check must not close the store under a running reader, so stop
	// is also the first cleanup to run.
	stop := sync.OnceFunc(func() { close(done); wg.Wait() })
	t.Cleanup(stop)
	for range readers {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				switch err := read(); {
				case err == nil:
					reads.Add(1)
				case errors.Is(err, flat.ErrPruned):
					// More than 20 heights were committed since LatestVersion.
				default:
					errs <- err
					return
				}
			}
		})
	}
	for i := 2; (i <= 300 || reads.Load() < wantReads) && i <= 20_000 && len(errs) == 0; i++ {
		set(s, "bank", "a", fmt.Sprint(i))
		set(s, "bank", "b", fmt.Sprint(i))
		commit(t, s)
	}
	stop()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, reads.Load(), int64(wantReads))
}

// A query gets a fresh cache even when the underlying reader is shared.
func TestLatestQueriesShareSnapshot(t *testing.T) {
	db := newDB(t)
	s := load(t, db, "wasm")
	set(s, "wasm", "a", "first")
	set(s, "wasm", "b", "old")
	commit(t, s)
	key := s.keysByName["wasm"]
	set(s, "wasm", "a", "pending")
	set(s, "wasm", "b", "new")
	var branches []types.CacheMultiStore
	for range 50 {
		branch, err := s.CacheMultiStoreWithVersion(1)
		require.NoError(t, err)
		require.Equal(t, "first", string(branch.GetKVStore(key).Get([]byte("a"))))
		branch.GetKVStore(key).Set([]byte("a"), []byte("private"))
		branches = append(branches, branch)
	}
	require.EqualValues(t, 1, db.Metrics().Snapshots.Count)
	commit(t, s)
	requireVersion(t, s, 2, state{"wasm": {"a": "pending", "b": "new"}})
	for _, branch := range branches {
		require.Equal(t, "private", string(branch.GetKVStore(key).Get([]byte("a"))))
		require.Equal(t, "old", string(branch.GetKVStore(key).Get([]byte("b"))))
		it := branch.GetKVStore(key).Iterator(nil, nil)
		require.True(t, it.Valid())
		require.Equal(t, "private", string(it.Value()))
		require.NoError(t, it.Close())
	}
}

func BenchmarkLatestQuery(b *testing.B) {
	s := load(b, newDB(b), "wasm")
	set(s, "wasm", "a", "value")
	commit(b, s)
	key := s.keysByName["wasm"]
	b.ReportAllocs()
	for b.Loop() {
		branch, err := s.CacheMultiStoreWithVersion(1)
		if err != nil {
			b.Fatal(err)
		}
		if len(branch.GetKVStore(key).Get([]byte("a"))) != 5 {
			b.Fatal("missing value")
		}
	}
}
