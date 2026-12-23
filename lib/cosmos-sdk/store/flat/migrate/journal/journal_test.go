package journal

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var testKeys = []types.StoreKey{types.NewKVStoreKey("bank"), types.NewKVStoreKey("wasm")}

func openMem(t *testing.T, fs vfs.FS) *Journal {
	t.Helper()
	j, err := Open("/journal", &pebble.Options{FS: fs})
	require.NoError(t, err)
	return j
}

func newRoot(t *testing.T, db dbm.DB) *rootmulti.Store {
	t.Helper()
	rs := rootmulti.NewStore(db, log.NewNopLogger())
	for _, k := range testKeys {
		rs.MountStoreWithDB(k, types.StoreTypeIAVL, nil)
	}
	require.NoError(t, rs.LoadLatestVersion())
	return rs
}

func blockHash(height int64) []byte {
	if height == 0 {
		return nil
	}
	return binary.BigEndian.AppendUint64(make([]byte, 24), uint64(height))
}

// chain drives an IAVL store and records its writes the way flat/capture does.
type chain struct {
	root    *rootmulti.Store
	journal *Journal
	header  tmproto.Header
	writes  map[string]map[string]flat.Value
}

func newChain(t *testing.T, db dbm.DB, j *Journal) *chain {
	c := &chain{root: newRoot(t, db), journal: j}
	c.clear()
	for _, key := range testKeys {
		c.root.AddListeners(key, []types.WriteListener{c})
	}
	return c
}

func (c *chain) clear() { c.writes = map[string]map[string]flat.Value{"bank": {}, "wasm": {}} }

func (c *chain) OnWrite(store types.StoreKey, key, value []byte, deleted bool) error {
	c.writes[store.Name()][string(key)] = flat.Value{Present: !deleted, Bytes: value}
	return nil
}

// execute commits the next block to IAVL but not to the journal, which is the
// state a crash before the journal sync leaves behind.
func (c *chain) execute(t *testing.T) types.CommitID {
	last := c.root.LastCommitID()
	h := last.Version + 1
	header := tmproto.Header{
		Height: h, Time: time.Unix(h, 0).UTC(), AppHash: last.Hash,
		LastBlockId: tmproto.BlockID{Hash: blockHash(h - 1)},
	}
	c.header = header
	rng := rand.New(rand.NewSource(h))
	block := c.root.CacheMultiStore()
	for _, key := range testKeys {
		s := block.GetKVStore(key)
		for range 20 {
			k := []byte{byte(rng.Intn(40) + 1)}
			switch rng.Intn(4) {
			case 0:
				s.Delete(k)
			case 1:
				s.Set(k, []byte{})
			default:
				s.Set(k, []byte(fmt.Sprint(h, rng.Int())))
			}
		}
		discarded := block.CacheMultiStore()
		discarded.GetKVStore(key).Set([]byte("discarded"), []byte("x"))
	}
	c.root.SetCommitHeader(header)
	block.Write()
	return c.root.Commit()
}

// next commits the next block to IAVL and returns its entry.
func (c *chain) next(t *testing.T) Entry {
	id := c.execute(t)
	e := Entry{Header: c.header, BlockHash: blockHash(id.Version), Root: id.Hash}
	for _, key := range testKeys {
		s := StoreWrites{Store: key.Name()}
		for _, k := range slices.Sorted(maps.Keys(c.writes[s.Store])) {
			s.Writes = append(s.Writes, Write{Key: []byte(k), New: c.writes[s.Store][k]})
		}
		e.Stores = append(e.Stores, s)
	}
	c.clear()
	return e
}

// try commits the next block and returns what the journal said.
func (c *chain) try(t *testing.T) (types.CommitID, error) {
	e := c.next(t)
	return c.root.LastCommitID(), c.journal.Append(e)
}

func (c *chain) commit(t *testing.T) types.CommitID {
	id, err := c.try(t)
	require.NoError(t, err)
	return id
}

func dump(s types.MultiStore) map[string]string {
	out := map[string]string{}
	for _, key := range testKeys {
		it := s.GetKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out[key.Name()+"/"+string(it.Key())] = string(it.Value())
		}
		it.Close()
	}
	return out
}

func TestEntryKeepsEmptyValuesAndDeletes(t *testing.T) {
	want := Entry{
		Header: tmproto.Header{Height: 3, Time: time.Unix(5, 6).UTC()}, BlockHash: []byte("b"), Root: []byte("r"),
		Stores: []StoreWrites{{Store: "bank"}, {Store: "wasm", Writes: []Write{
			{Key: []byte{0}, New: flat.Value{Present: true, Bytes: []byte{}}},
			{Key: []byte{0, 0}},
			{Key: []byte{1}, New: flat.Value{Present: true, Bytes: []byte{0}}},
		}}},
	}
	b, err := want.encode()
	require.NoError(t, err)
	got, err := decodeEntry(b)
	require.NoError(t, err)
	require.Equal(t, want, got)
	for i := range b {
		_, err := decodeEntry(b[:i])
		require.Error(t, err, "truncated at %d", i)
	}
}

func FuzzDecodeEntry(f *testing.F) {
	b, _ := Entry{Header: tmproto.Header{Height: 1}, Stores: []StoreWrites{{Store: "a", Writes: []Write{{Key: []byte("k")}}}}}.encode()
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		e, err := decodeEntry(b)
		if err != nil {
			return
		}
		again, err := e.encode()
		require.NoError(t, err)
		e2, err := decodeEntry(again)
		require.NoError(t, err)
		require.True(t, reflect.DeepEqual(e, e2))
	})
}

// The journal must reproduce the source exactly, including the IAVL hash,
// which also covers writes that leave a value unchanged.
func TestReplayMatchesSourceWhileBlocksArrive(t *testing.T) {
	const blocks = 600 // crosses two prunes
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	src := newChain(t, dbm.NewMemDB(), j)
	targetDB := dbm.NewMemDB()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- NewReplayer(j, newRoot(t, targetDB), testKeys, types.CommitID{}).Follow(ctx)
	}()
	for range blocks / 2 {
		src.commit(t)
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	// A restarted replayer resumes from the target's own height.
	for range blocks / 2 {
		src.commit(t)
	}
	target := newRoot(t, targetDB)
	got, err := NewReplayer(j, target, testKeys, types.CommitID{}).CatchUp(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, blocks, got)
	require.Equal(t, src.root.LastCommitID(), target.LastCommitID())
	require.Equal(t, dump(src.root), dump(target))

	info, err := target.GetCommitInfo(blocks)
	require.NoError(t, err)
	require.Equal(t, time.Unix(blocks, 0).UTC(), info.Timestamp, "historical block time must survive replay")
	base, tip, ok := j.Range()
	require.True(t, ok)
	require.EqualValues(t, 2*pruneEvery, base)
	require.EqualValues(t, blocks, tip)
	require.NoError(t, j.Prune(blocks))
	require.Zero(t, j.Bytes())
}

// The copy is taken at height 5 while the journal already holds blocks from
// before the checkpoint.
func TestReplayStartsAtTheImport(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	src := newChain(t, dbm.NewMemDB(), j)
	var at5 types.CommitID
	target := newRoot(t, dbm.NewMemDB())
	for h := range 5 {
		if h == 4 {
			at5 = src.commit(t)
			b := target.CacheMultiStore()
			for _, key := range testKeys {
				it := src.root.GetKVStore(key).Iterator(nil, nil)
				for ; it.Valid(); it.Next() {
					b.GetKVStore(key).Set(it.Key(), it.Value())
				}
				it.Close()
			}
			b.Write()
			target.Commit()
			break
		}
		src.commit(t)
		target.Commit()
	}
	for range 7 {
		src.commit(t)
	}
	wrong := types.CommitID{Version: 5, Hash: []byte("another chain")}
	_, err := NewReplayer(j, target, testKeys, wrong).CatchUp(context.Background())
	require.ErrorIs(t, err, ErrConflict)
	_, err = NewReplayer(j, target, testKeys, types.CommitID{Version: 6}).CatchUp(context.Background())
	require.ErrorIs(t, err, ErrConflict)

	got, err := NewReplayer(j, target, testKeys, at5).CatchUp(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 12, got)
	require.Equal(t, dump(src.root), dump(target))
}

// Every synced entry survives a power loss. The block that IAVL committed and
// the journal missed is reported, and recording cannot continue past it.
func TestCrashBetweenCommitAndJournal(t *testing.T) {
	fs := vfs.NewStrictMem()
	j := openMem(t, fs)
	db := dbm.NewMemDB()
	src := newChain(t, db, j)
	for range 9 {
		src.commit(t)
	}
	src.execute(t)
	fs.SetIgnoreSyncs(true)
	require.NoError(t, j.Close())
	fs.ResetToSyncedState()
	fs.SetIgnoreSyncs(false)

	j = openMem(t, fs)
	defer j.Close()
	base, tip, ok := j.Range()
	require.True(t, ok)
	require.EqualValues(t, 0, base)
	require.EqualValues(t, 9, tip)
	src = newChain(t, db, j)
	require.ErrorIs(t, j.Recover(src.root.LastCommitID(), types.CommitID{}, 4), ErrGap)

	_, err := src.try(t)
	require.ErrorIs(t, err, ErrGap)
	require.ErrorIs(t, j.Wait(context.Background(), 9), ErrGap, "the replayer must learn that recording stopped")
	require.NoError(t, j.Wait(context.Background(), 8), "entries before the gap stay readable")
	_, tip, _ = j.Range()
	require.EqualValues(t, 9, tip)
}

func TestRecover(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	require.NoError(t, j.Recover(types.CommitID{Version: 7}, types.CommitID{}, 0), "nothing recorded and no copy yet")
	require.ErrorIs(t, j.Recover(types.CommitID{Version: 7}, types.CommitID{}, 5), ErrGap, "a copy without its journal")

	src := newChain(t, dbm.NewMemDB(), j)
	var ids []types.CommitID
	for range 10 {
		ids = append(ids, src.commit(t))
	}
	require.NoError(t, j.Recover(ids[9], types.CommitID{}, 10))
	require.ErrorIs(t, j.Recover(types.CommitID{Version: 10, Hash: ids[8].Hash}, types.CommitID{}, 0), ErrConflict)
	require.ErrorIs(t, j.Recover(ids[6], types.CommitID{}, 8), ErrConflict, "flat store kept abandoned blocks")

	require.NoError(t, src.root.RollbackToVersion(7))
	require.NoError(t, j.Recover(src.root.LastCommitID(), types.CommitID{}, 7))
	_, tip, _ := j.Range()
	require.EqualValues(t, 7, tip)
	src.commit(t)

	require.NoError(t, j.Prune(8))
	require.ErrorIs(t, j.Recover(ids[6], types.CommitID{}, 0), ErrConflict, "the rollback target was already pruned")
	require.NoError(t, j.Reset())
	_, _, ok := j.Range()
	require.False(t, ok)
}

func TestAppendRejectsWrongParents(t *testing.T) {
	good := func(h int64) Entry {
		return Entry{
			Header:    tmproto.Header{Height: h, AppHash: blockHash(h - 1), LastBlockId: tmproto.BlockID{Hash: blockHash(h - 1)}},
			BlockHash: blockHash(h), Root: blockHash(h), Stores: []StoreWrites{{Store: "bank"}},
		}
	}
	for name, tc := range map[string]struct {
		edit func(*Entry)
		want error
	}{
		"skipped height": {func(e *Entry) { *e = good(9) }, ErrGap},
		"repeat":         {func(e *Entry) { *e = good(7) }, ErrGap},
		"block hash":     {func(e *Entry) { e.Header.LastBlockId.Hash = []byte("x") }, ErrConflict},
		"app hash":       {func(e *Entry) { e.Header.AppHash = []byte("x") }, ErrConflict},
		"new store":      {func(e *Entry) { e.Stores = append(e.Stores, StoreWrites{Store: "new"}) }, ErrConflict},
		"no block hash":  {func(e *Entry) { e.BlockHash = nil }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			fs := vfs.NewMem()
			j := openMem(t, fs)
			require.NoError(t, j.Append(good(7)))
			bad := good(8)
			tc.edit(&bad)
			err := j.Append(bad)
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.Equal(t, err, j.Append(good(8)), "a failure must stick")
			require.NoError(t, j.Close())
			j = openMem(t, fs)
			defer j.Close()
			require.NoError(t, j.Append(good(8)))
		})
	}
}

func TestOpenFindsMissingEntry(t *testing.T) {
	fs := vfs.NewMem()
	j := openMem(t, fs)
	src := newChain(t, dbm.NewMemDB(), j)
	for range 5 {
		src.commit(t)
	}
	require.NoError(t, j.db.Delete(entryKey(3), pebble.Sync))
	require.NoError(t, j.Close())
	_, err := Open("/journal", &pebble.Options{FS: fs})
	require.ErrorIs(t, err, ErrGap)
}

func TestSizeLimitStopsRecording(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	j.maxBytes = 2000
	src := newChain(t, dbm.NewMemDB(), j)
	var full error
	for full == nil {
		_, full = src.try(t)
	}
	require.ErrorIs(t, full, ErrFull)
	require.LessOrEqual(t, j.Bytes(), j.maxBytes)
	target := newRoot(t, dbm.NewMemDB())
	err := NewReplayer(j, target, testKeys, types.CommitID{}).Follow(context.Background())
	require.ErrorIs(t, err, ErrFull)
	_, tip, _ := j.Range()
	require.Equal(t, tip, target.LastCommitID().Version, "recorded blocks are applied before the error")
}

type brokenTarget struct{ *rootmulti.Store }

func (brokenTarget) Commit() types.CommitID { panic(errors.New("disk failed")) }

func TestReplayReportsTargetPanic(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	newChain(t, dbm.NewMemDB(), j).commit(t)
	target := brokenTarget{newRoot(t, dbm.NewMemDB())}
	_, err := NewReplayer(j, target, testKeys, types.CommitID{}).CatchUp(context.Background())
	require.ErrorContains(t, err, "disk failed")
	_, err = NewReplayer(j, target, testKeys[:1], types.CommitID{}).CatchUp(context.Background())
	require.ErrorIs(t, err, ErrConflict)
}

// signalingTarget reports each height it commits.
type signalingTarget struct {
	*rootmulti.Store
	committed chan int64
}

func (s signalingTarget) Commit() types.CommitID {
	id := s.Store.Commit()
	s.committed <- id.Version
	return id
}

// TestFollowAfterRebuild: a gap emptied the journal, and a new import starts at
// the journal's base, inside it, at its tip, or above it, at one of the blocks
// that IAVL has committed and that still wait for Append. The follower starts
// before or after they arrive. It must reach the last block each time.
func TestFollowAfterRebuild(t *testing.T) {
	const gapEnd, tip, last = 3, 5, 8
	for round := range 20 {
		for imported := int64(gapEnd); imported <= last; imported++ {
			for _, early := range []bool{true, false} {
				j := openMem(t, vfs.NewMem())
				src, target := newChain(t, dbm.NewMemDB(), j), newRoot(t, dbm.NewMemDB())
				var entries []Entry
				for range last {
					entries = append(entries, src.next(t))
				}
				require.NoError(t, j.Append(entries[0]))
				require.ErrorIs(t, j.Append(entries[2]), ErrGap)
				require.NoError(t, j.Reset())
				for _, e := range entries[gapEnd:tip] {
					require.NoError(t, j.Append(e))
				}
				builder := NewReplayer(j, target, testKeys, types.CommitID{})
				for _, e := range entries[:imported] {
					require.NoError(t, builder.apply(e))
				}

				ctx, cancel := context.WithCancel(context.Background())
				ended, committed := make(chan error, 1), make(chan int64, last)
				follow := func() {
					id := types.CommitID{Version: imported, Hash: entries[imported-1].Root}
					ended <- NewReplayer(j, signalingTarget{target, committed}, testKeys, id).Follow(ctx)
				}
				if early {
					go follow()
					time.Sleep(time.Duration(round) * 50 * time.Microsecond)
				}
				for _, e := range entries[tip:] {
					require.NoError(t, j.Append(e))
				}
				if !early {
					go follow()
				}
				for h := imported + 1; h <= last; h++ {
					select {
					case got := <-committed:
						require.Equal(t, h, got)
					case <-time.After(20 * time.Second):
						t.Fatalf("no block %d: imported at %d, early=%v", h, imported, early)
					}
				}
				cancel()
				require.ErrorIs(t, <-ended, context.Canceled)
				require.Equal(t, dump(src.root), dump(target))
				require.NoError(t, j.Close())
			}
		}
	}
}

func TestFailWakesTheReplayer(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	src := newChain(t, dbm.NewMemDB(), j)
	src.commit(t)
	target := newRoot(t, dbm.NewMemDB())
	replayer := NewReplayer(j, target, testKeys, types.CommitID{})
	done := make(chan error, 1)
	go func() { done <- replayer.Follow(context.Background()) }()

	stopped := errors.New("capture stopped")
	j.Fail(stopped)
	j.Fail(errors.New("later"))
	require.ErrorIs(t, <-done, stopped)
	require.EqualValues(t, 1, target.LastCommitID().Version, "recorded blocks are applied first")
	_, err := src.try(t)
	require.ErrorIs(t, err, stopped)
	require.ErrorIs(t, replayer.Ready(src.root.LastCommitID()), stopped)
}

// Without entries, a copy past its import may hold blocks that the source has
// rolled back and executed again, even if the heights agree.
func TestRecoverWithoutEntries(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	last := types.CommitID{Version: 7, Hash: []byte("app hash at 7")}
	require.NoError(t, j.Recover(last, last, 7), "imported from the stopped source")
	for name, imported := range map[string]types.CommitID{
		"followed since": {Version: 5, Hash: []byte("app hash at 5")},
		"abandoned":      {Version: 7, Hash: []byte("another block 7")},
		"unknown":        {},
	} {
		require.ErrorIs(t, j.Recover(last, imported, 7), ErrConflict, name)
	}
}

func TestReady(t *testing.T) {
	j := openMem(t, vfs.NewMem())
	defer j.Close()
	src, target := newChain(t, dbm.NewMemDB(), j), newRoot(t, dbm.NewMemDB())
	src.commit(t)
	second := src.commit(t)
	replayer := NewReplayer(j, target, testKeys, types.CommitID{})
	require.ErrorIs(t, replayer.Ready(second), ErrGap, "behind")
	_, err := replayer.CatchUp(context.Background())
	require.NoError(t, err)
	require.NoError(t, replayer.Ready(second))
	require.ErrorIs(t, replayer.Ready(types.CommitID{Version: 2, Hash: []byte("other")}), ErrConflict)
	require.ErrorIs(t, replayer.Ready(src.execute(t)), ErrGap, "the source committed a block the journal lacks")

	// A node that stopped for the import has no journal at all.
	empty := openMem(t, vfs.NewMem())
	defer empty.Close()
	require.NoError(t, NewReplayer(empty, target, testKeys, second).Ready(second))
	require.ErrorIs(t, NewReplayer(empty, target, testKeys, types.CommitID{Version: 1, Hash: second.Hash}).Ready(second), ErrGap)
	require.ErrorIs(t, NewReplayer(empty, target, testKeys, types.CommitID{Version: 2}).Ready(second), ErrConflict)
}
