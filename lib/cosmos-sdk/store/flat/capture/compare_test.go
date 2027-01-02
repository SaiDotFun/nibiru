package capture

import (
	"context"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// altered is a journal that receives other writes than the capture recorded.
// The entry keeps its app hash, so the journal's own checks accept it.
type altered struct {
	*journal.Journal
	alter func(*journal.Entry)
}

func (a altered) Append(e journal.Entry) error {
	a.alter(&e)
	return a.Journal.Append(e)
}

// followed is a node with a flat copy imported at height 3.
type followed struct {
	smallApp
	source   dbm.DB
	db       *pebble.DB
	copied   *multi.Store
	replayer *journal.Replayer
	copy     flatswitch.Copy
}

func follow(t testing.TB, source dbm.DB, pruning pruningtypes.PruningOptions, alter func(*journal.Entry)) *followed {
	t.Helper()
	f := &followed{smallApp: newSmallApp(t, source, nil, switchStores...), source: source}
	f.CommitMultiStore().SetPruning(pruning)
	j, err := journal.Open(filepath.Join(t.TempDir(), "journal"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, j.Close()) })
	require.NoError(t, Attach(f.BaseApp, altered{j, alter}))
	f.db, err = pebble.Open(filepath.Join(t.TempDir(), "flat"), &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.db.Close()) })

	for range 3 {
		linkedBlock(f.smallApp)
	}
	importInto(t, f.smallApp, f.db)
	_, f.copied = newFlatApp(t, f.db)
	t.Cleanup(func() { require.NoError(t, f.copied.Close()) })
	var keys []types.StoreKey
	for _, name := range switchStores {
		keys = append(keys, f.copied.StoreKeysByName()[name])
	}
	f.replayer = journal.NewReplayer(j, f.copied, keys, f.LastCommitID())
	f.copy = flatswitch.Copy{DB: f.db, Store: f.copied, Journal: j, Keys: keys, Imported: f.LastCommitID()}
	return f
}

func (f *followed) catchUp(t testing.TB) int64 {
	t.Helper()
	_, err := f.replayer.CatchUp(context.Background())
	require.NoError(t, err)
	return f.copied.LastCommitID().Version
}

func (f *followed) check(t testing.TB) *BlockCheck {
	t.Helper()
	c, err := NewBlockCheck(f.source, f.db, nil)
	require.NoError(t, err)
	return c
}

func requireHeight(t testing.TB, c *BlockCheck, want int64) {
	t.Helper()
	got, err := c.Height()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

var keepAll = pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)

func TestBlockCheckNamesWhatTheCopyMissed(t *testing.T) {
	present := func(b ...byte) flat.Value { return flat.Value{Present: true, Bytes: b} }
	// Each case changes the entry of height 5 in store "b", whose writes are the
	// keys h3 (deleted), h5 and last.
	for name, tc := range map[string]struct {
		alter func([]journal.Write) []journal.Write
		want  live.KeyDifference
	}{
		"missed write": {
			func(w []journal.Write) []journal.Write { return slices.Delete(w, 1, 2) },
			live.KeyDifference{Key: []byte{'h', 5}, Source: present()},
		},
		"missed delete": {
			func(w []journal.Write) []journal.Write { return slices.Delete(w, 0, 1) },
			live.KeyDifference{Key: []byte{'h', 3}, Copy: present()},
		},
		"wrong value": {
			func(w []journal.Write) []journal.Write { w[2].New = present(99); return w },
			live.KeyDifference{Key: []byte("last"), Source: present(5), Copy: present(99)},
		},
		"write that IAVL does not have": {
			func(w []journal.Write) []journal.Write {
				return append(w, journal.Write{Key: []byte("x"), New: present(1)})
			},
			live.KeyDifference{Key: []byte("x"), Copy: present(1)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := follow(t, dbm.NewMemDB(), keepAll, func(e *journal.Entry) {
				if e.Height() == 5 {
					require.Equal(t, "b", e.Stores[1].Store)
					require.Len(t, e.Stores[1].Writes, 3)
					e.Stores[1].Writes = tc.alter(e.Stores[1].Writes)
				}
			})
			for range 3 {
				linkedBlock(f.smallApp)
			}
			require.EqualValues(t, 6, f.catchUp(t))
			// What the switch checked until now accepts the copy.
			require.NoError(t, f.replayer.Ready(f.LastCommitID()))
			_, err := flatswitch.Check(t.Context(), f.db, t.TempDir(), 1)
			require.NoError(t, err)

			require.NoError(t, f.check(t).Start(3))
			for range 2 { // the second time as after a restart
				c := f.check(t)
				var got *live.Difference
				require.ErrorAs(t, c.Advance(t.Context(), 6), &got)
				require.NotErrorIs(t, got, flat.ErrCorrupt)
				require.EqualValues(t, 5, got.Height)
				require.Len(t, got.Stores, 1)
				require.Equal(t, "b", got.Stores[0].Store)
				require.Len(t, got.Stores[0].Keys, 1)
				diff := got.Stores[0].Keys[0]
				require.Equal(t, tc.want.Key, diff.Key)
				require.True(t, equal(tc.want.Source, diff.Source), "%v", diff)
				require.True(t, equal(tc.want.Copy, diff.Copy), "%v", diff)
				requireHeight(t, c, 4)
			}
		})
	}
}

// A node that commits, prunes and is copied while the check reads it gives no
// false alarm. The blocks write equal values, write and delete a key at once,
// leave a store alone and empty it.
func TestBlockCheckBesideARunningNode(t *testing.T) {
	const blocks = 200
	f := follow(t, dbm.NewMemDB(), pruningtypes.NewCustomPruningOptions(100, 10), func(*journal.Entry) {})
	rng := rand.New(rand.NewSource(1))
	emptied := 0
	write := func(i int, store types.KVStore, h int64) {
		if i == 1 && h%2 == 0 {
			return
		}
		if h%20 == 5 {
			var keys [][]byte
			it := store.Iterator(nil, nil)
			for ; it.Valid(); it.Next() {
				keys = append(keys, it.Key())
			}
			_ = it.Close()
			for _, key := range keys {
				store.Delete(key)
			}
			store.Set([]byte("both"), []byte("x"))
			store.Delete([]byte("both"))
			emptied++
			return
		}
		for range rng.Intn(8) {
			key := []byte{byte(rng.Intn(10))}
			if rng.Intn(3) == 0 {
				store.Delete(key)
			} else {
				store.Set(key, []byte{byte(rng.Intn(2))}[:rng.Intn(2)])
			}
		}
	}

	c := f.check(t)
	require.NoError(t, c.Start(3))
	// The node waits when it is 50 blocks ahead. At 100 its pruning would win,
	// which is ErrGap and no false alarm.
	ran := make(chan int64, 50)
	go func() {
		defer close(ran)
		for range blocks {
			writeBlock(f.smallApp, write)
			ran <- f.LastBlockHeight()
		}
	}()
	for range ran {
		if err := c.Advance(t.Context(), f.catchUp(t)); err != nil {
			for range ran { // let the node stop first
			}
			t.Fatal(err)
		}
	}
	require.NoError(t, c.Advance(t.Context(), f.catchUp(t)))
	requireHeight(t, c, 3+blocks)
	require.Positive(t, emptied)
	_, err := live.Compare(t.Context(), f.source, f.db, 3+blocks, live.CompareOptions{})
	require.NoError(t, err, "equal blocks add up to an equal state")
}

// With pruning=everything the check works as long as it keeps up. If it falls
// behind it says so, and goes on after a new comparison of the whole state.
func TestBlockCheckReportsPrunedHeights(t *testing.T) {
	f := follow(t, dbm.NewMemDB(), pruningtypes.NewPruningOptions(pruningtypes.PruningEverything), func(*journal.Entry) {})
	c := f.check(t)
	require.NoError(t, c.Start(3))
	for range 30 {
		linkedBlock(f.smallApp)
		require.NoError(t, c.Advance(t.Context(), f.catchUp(t)))
	}
	requireHeight(t, c, 33)

	// A full comparison outlives the height it started at, which only the
	// checkpoint keeps. It still counts, because every block after it was equal.
	require.ErrorIs(t, c.Ready(33), ErrGap, "the whole state was never compared")
	checkpoint := dbm.NewMemDB()
	it, err := f.source.Iterator(nil, nil)
	require.NoError(t, err)
	for ; it.Valid(); it.Next() {
		require.NoError(t, checkpoint.Set(it.Key(), it.Value()))
	}
	require.NoError(t, it.Close())
	for range 25 {
		linkedBlock(f.smallApp)
		require.NoError(t, c.Advance(t.Context(), f.catchUp(t)))
	}
	_, err = live.Compare(t.Context(), checkpoint, f.db, 33, live.CompareOptions{})
	require.NoError(t, err)
	require.NoError(t, c.Whole(33))
	require.NoError(t, f.check(t).Ready(58), "after a restart")
	require.ErrorIs(t, c.Ready(59), ErrGap)
	require.ErrorIs(t, c.Whole(2), ErrGap, "before the first compared block")
	require.ErrorIs(t, c.Whole(59), ErrGap, "after the last one")

	for range 30 {
		linkedBlock(f.smallApp)
	}
	tip := f.catchUp(t)
	require.ErrorIs(t, c.Advance(t.Context(), tip), ErrGap)
	require.ErrorIs(t, f.check(t).Advance(t.Context(), tip), ErrGap, "after a restart")

	require.NoError(t, c.Start(tip))
	linkedBlock(f.smallApp)
	require.NoError(t, c.Advance(t.Context(), f.catchUp(t)))
	requireHeight(t, c, tip+1)
	require.ErrorIs(t, c.Ready(tip+1), ErrGap, "Start forgets the old comparison")

	// At the switch the node is stopped, so no block follows the full comparison.
	_, err = live.Compare(t.Context(), f.source, f.db, tip+1, live.CompareOptions{})
	require.NoError(t, err)
	require.NoError(t, c.Start(tip+1))
	require.NoError(t, c.Whole(tip+1))
	require.NoError(t, f.check(t).Ready(tip+1), "after a restart")
}

func TestBlockCheckForgetsAHeightThatWasRolledBack(t *testing.T) {
	f := follow(t, dbm.NewMemDB(), keepAll, func(*journal.Entry) {})
	c := f.check(t)
	require.ErrorIs(t, c.Advance(t.Context(), 3), ErrGap, "never started")
	require.ErrorIs(t, c.Start(4), ErrGap, "neither database has it")
	require.NoError(t, c.Start(3))
	for range 3 {
		linkedBlock(f.smallApp)
	}
	require.NoError(t, c.Advance(t.Context(), f.catchUp(t)))
	requireHeight(t, f.check(t), 6)

	require.NoError(t, f.CommitMultiStore().RollbackToVersion(5))
	_, err := f.check(t).Height()
	require.ErrorIs(t, err, ErrGap, "height 6 is gone")
	again := newSmallApp(t, f.source, nil, switchStores...)
	writeBlock(again, func(_ int, store types.KVStore, _ int64) { store.Set([]byte("other"), []byte("block")) })
	require.EqualValues(t, 6, again.LastBlockHeight())
	_, err = f.check(t).Height()
	require.ErrorIs(t, err, ErrGap, "height 6 is another block")
}

// Finish switches only if the check has shown that the copy equals IAVL. Any
// other result comes back unchanged, so the caller does not import again.
func TestFinishAsksTheBlockCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		wrong, whole bool
	}{
		"equal":                          {whole: true},
		"a block differs":                {whole: true, wrong: true},
		"the whole state never compared": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := follow(t, dbm.NewMemDB(), keepAll, func(e *journal.Entry) {
				if tc.wrong && e.Height() == 5 {
					e.Stores[1].Writes = e.Stores[1].Writes[1:]
				}
			})
			c := f.check(t)
			require.NoError(t, c.Start(3))
			if tc.whole {
				_, err := live.Compare(t.Context(), f.source, f.db, 3, live.CompareOptions{})
				require.NoError(t, err)
				require.NoError(t, c.Whole(3))
			}
			for range 3 {
				linkedBlock(f.smallApp)
			}
			f.copy.Check = func(ctx context.Context, height int64) error {
				if err := c.Advance(ctx, height); err != nil {
					return err
				}
				return c.Ready(height)
			}
			for range 2 { // Finish can be repeated
				err := flatswitch.Finish(t.Context(), f.copy, f.CommitMultiStore().(flatswitch.Source), 7)
				recorded, readErr := flatswitch.Recorded(f.db)
				require.NoError(t, readErr)
				if tc.whole && !tc.wrong {
					require.NoError(t, err)
					require.EqualValues(t, 7, recorded)
					continue
				}
				require.NotErrorIs(t, err, flatswitch.ErrNotReady)
				require.Zero(t, recorded, "the node stays on IAVL")
				if tc.wrong {
					var diff *live.Difference
					require.ErrorAs(t, err, &diff)
					require.EqualValues(t, 5, diff.Height)
				} else {
					require.ErrorIs(t, err, ErrGap)
				}
			}
		})
	}
}
