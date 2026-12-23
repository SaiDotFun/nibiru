//go:build pebbledb

package oldheights_test

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/oldheights"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const switchAt = 41 // U, the first flat block

var keys = []types.StoreKey{types.NewKVStoreKey("bank"), types.NewKVStoreKey("wasm")}

type store interface {
	types.CommitMultiStore
	SetCommitHeader(tmproto.Header)
}

type versioned interface {
	CacheMultiStoreWithVersion(int64) (types.CacheMultiStore, error)
}

func load(t *testing.T, s store, opts pruningtypes.PruningOptions) {
	t.Helper()
	s.SetPruning(opts)
	for _, key := range keys {
		s.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	require.NoError(t, s.LoadLatestVersion())
}

func commit(t *testing.T, s store) {
	t.Helper()
	h := s.LastCommitID().Version + 1
	rng := rand.New(rand.NewSource(h))
	for _, key := range keys {
		for range 6 {
			k, kv := []byte{1, byte(rng.Intn(16))}, s.GetKVStore(key)
			if rng.Intn(4) == 0 {
				kv.Delete(k)
			} else {
				kv.Set(k, []byte{byte(h), byte(rng.Int())})
			}
		}
	}
	s.SetCommitHeader(tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC()})
	require.Equal(t, h, s.Commit().Version)
}

func dump(ms types.MultiStore) (out []string) {
	for _, key := range keys {
		it := ms.GetKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, fmt.Sprintf("%s/%X=%X", key.Name(), it.Key(), it.Value()))
		}
		it.Close()
	}
	return out
}

func at(s versioned, height int64) ([]string, error) {
	ms, err := s.CacheMultiStoreWithVersion(height)
	if err != nil {
		return nil, err
	}
	return dump(ms), nil
}

func openFlat(t *testing.T, fs vfs.FS, name string) *dbm.PebbleDB {
	t.Helper()
	db, err := dbm.NewPebbleDBWithOpts(name, "", &pebble.Options{FS: fs})
	require.NoError(t, err)
	return db
}

// waitPruned waits until the pass of tip has deleted all that it may.
func waitPruned(t *testing.T, db *pebble.DB, cutoff int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		covered, err := history.ReadCoverage(db)
		require.NoError(t, err)
		it, err := db.NewIter(&pebble.IterOptions{
			LowerBound: flat.ChangedKey(0, "", nil), UpperBound: flat.ChangedKey(cutoff+1, "", nil),
		})
		require.NoError(t, err)
		defer it.Close()
		return covered.Oldest >= cutoff && !it.First()
	}, 20*time.Second, time.Millisecond)
}

// TestHeightsAfterTheSwitch runs a node through the switch with its own pruning
// settings on both stores, and asks for every height after each block. Another
// IAVL store that never prunes says what each height must hold.
func TestHeightsAfterTheSwitch(t *testing.T) {
	const last = switchAt - 1
	for _, tc := range []struct {
		name     string
		opts     pruningtypes.PruningOptions
		importAt int64
		tip      int64
	}{
		{"default", pruningtypes.NewPruningOptions(pruningtypes.PruningDefault), 30, 60},
		{"nothing", pruningtypes.NewPruningOptions(pruningtypes.PruningNothing), 30, 60},
		{"everything", pruningtypes.NewPruningOptions(pruningtypes.PruningEverything), 30, 65},
		{"custom", pruningtypes.NewCustomPruningOptions(25, 10), 30, 90},
		{"custom, import at the end", pruningtypes.NewCustomPruningOptions(25, 10), last, 90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nop := log.NewNopLogger()
			reference, iavlDB := rootmulti.NewStore(dbm.NewMemDB(), nop), dbm.NewMemDB()
			load(t, reference, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
			iavl := rootmulti.NewStore(iavlDB, nop)
			load(t, iavl, tc.opts)

			// The copy starts at importAt and follows the node to the switch.
			fs := vfs.NewMem()
			flatDB := openFlat(t, fs, "flat")
			defer flatDB.Close()
			var node *multi.Store
			for h := int64(1); h <= last; h++ {
				commit(t, reference)
				commit(t, iavl)
				if node != nil {
					commit(t, node)
				}
				if h == tc.importAt {
					_, err := live.Import(context.Background(), iavlDB, flatDB, live.Options{Height: h})
					require.NoError(t, err)
					_, err = multi.Adopt(flatDB.DB(), h, time.Unix(h, 0).UTC())
					require.NoError(t, err)
					node = multi.NewStore(flatDB.DB(), nop)
					load(t, node, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
				}
			}
			require.NoError(t, node.Close())
			source, err := iavl.GetCommitInfo(last)
			require.NoError(t, err)
			require.NoError(t, multi.HandOff(flatDB.DB(), source))
			node = multi.NewStore(flatDB.DB(), nop)
			defer func() { require.NoError(t, node.Close()) }()
			load(t, node, tc.opts)
			routed, err := router.NewStore(node, flatDB.DB(), iavlDB, nop)
			require.NoError(t, err)

			keep, all := int64(tc.opts.KeepRecent), tc.opts.Strategy == pruningtypes.PruningNothing
			var free int64
			for tip := int64(last); ; {
				kept := max(tip-keep, 1)
				if all {
					kept = 1
				}
				if !all && tip > last && tip%int64(tc.opts.Interval) == 0 {
					waitPruned(t, flatDB.DB(), kept)
				}
				report, err := oldheights.Check(flatDB.DB(), iavlDB, tc.opts)
				require.NoError(t, err)
				require.EqualValues(t, tip, report.Tip)
				require.EqualValues(t, last, report.LastIAVL)

				// Every height that the settings keep answers, and the report
				// names exactly those that only the old database has.
				var needed, proofs oldheights.Range
				grow := func(r *oldheights.Range, h int64) {
					if r.Empty() {
						r.First = h
					}
					r.Last = h
				}
				for h := kept; h <= tip; h++ {
					want, err := at(reference, h)
					require.NoError(t, err)
					got, err := at(routed, h)
					require.NoError(t, err, "tip %d, height %d", tip, h)
					require.Equal(t, want, got, "tip %d, height %d", tip, h)
					if got, err = at(node, h); err != nil {
						require.LessOrEqual(t, h, int64(last), "tip %d: only flat has height %d", tip, h)
						grow(&needed, h)
						continue
					}
					require.Equal(t, want, got, "tip %d, height %d on flat alone", tip, h)
					if h <= last {
						grow(&proofs, h)
					}
				}
				require.Equal(t, needed, report.Needed, "tip %d", tip)
				require.Equal(t, proofs, report.ProofsOnly, "tip %d", tip)
				require.Equal(t, needed.Empty() && proofs.Empty(), report.Free())
				var onlyOld oldheights.Range
				for h := int64(1); h <= last; h++ {
					_, flatErr := at(node, h)
					if _, err := at(routed, h); err == nil && flatErr != nil {
						grow(&onlyOld, h)
					}
				}
				require.Equal(t, onlyOld, report.OnlyOld, "tip %d", tip)
				if report.Free() && free == 0 {
					free = tip
				}

				rollBack(t, fs, flatDB.DB(), node, reference, source, tip, kept)
				if tip == tc.tip {
					break
				}
				commit(t, reference)
				commit(t, node)
				tip++
			}

			report, err := oldheights.Check(flatDB.DB(), iavlDB, tc.opts)
			require.NoError(t, err)
			switch {
			case all:
				require.Zero(t, report.FreeAt)
				require.Zero(t, free)
			case tc.opts.Strategy == pruningtypes.PruningDefault:
				require.EqualValues(t, switchAt+362_880, report.FreeAt)
				require.Zero(t, free)
			default:
				require.EqualValues(t, switchAt+keep, free)
				require.Equal(t, free, report.FreeAt)
			}
		})
	}
}

// rollBack rolls a copy of the node back to the last IAVL height and runs it to
// tip again. That must work for as long as the settings keep that height.
func rollBack(
	t *testing.T, fs vfs.FS, db *pebble.DB, node *multi.Store, reference *rootmulti.Store,
	source *types.CommitInfo, tip, kept int64,
) {
	t.Helper()
	name := fmt.Sprintf("copy-%d", tip)
	require.NoError(t, db.Checkpoint(name+".db"))
	copied := openFlat(t, fs, name)
	defer func() {
		require.NoError(t, copied.Close())
		require.NoError(t, fs.RemoveAll(name+".db"))
	}()
	covered, err := history.ReadCoverage(copied.DB())
	require.NoError(t, err)
	s := multi.NewStore(copied.DB(), log.NewNopLogger())
	defer s.Close()
	load(t, s, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))

	err = s.RollbackToVersion(source.Version)
	if covered.Oldest > source.Version {
		require.ErrorIs(t, err, flat.ErrPruned)
		require.Greater(t, kept, source.Version, "tip %d: the settings keep height %d", tip, source.Version)
		require.Equal(t, node.LastCommitID(), s.LastCommitID(), "a refused rollback changes nothing")
		return
	}
	require.NoError(t, err, "tip %d", tip)
	require.Equal(t, source.CommitID(), s.LastCommitID(), "the next header carries the IAVL hash")
	want, err := at(reference, source.Version)
	require.NoError(t, err)
	require.Equal(t, want, dump(s))
	for s.LastCommitID().Version < tip {
		commit(t, s)
	}
	require.Equal(t, node.LastCommitID(), s.LastCommitID())
}

// The settings can ask for more than flat still has, and a database that the
// node did not run on says nothing about it.
func TestCheckRefusesOrKeeps(t *testing.T) {
	nop := log.NewNopLogger()
	iavlDB, flatDB := dbm.NewMemDB(), openFlat(t, vfs.NewMem(), "flat")
	defer flatDB.Close()
	iavl := rootmulti.NewStore(iavlDB, nop)
	nothing := pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)
	load(t, iavl, nothing)
	for range 10 {
		commit(t, iavl)
	}
	_, err := oldheights.Check(flatDB.DB(), iavlDB, nothing)
	require.ErrorContains(t, err, "did not take over")
	_, err = live.Import(context.Background(), iavlDB, flatDB, live.Options{Height: 10})
	require.NoError(t, err)
	_, err = multi.Adopt(flatDB.DB(), 10, time.Unix(10, 0).UTC())
	require.NoError(t, err)
	node := multi.NewStore(flatDB.DB(), nop)
	defer node.Close()
	load(t, node, nothing)
	for range 20 {
		commit(t, node)
	}
	// An operator prunes to the last 5 heights and then raises the setting.
	require.NoError(t, node.PruneStores(true, []int64{24}))
	report, err := oldheights.Check(flatDB.DB(), iavlDB, pruningtypes.NewCustomPruningOptions(5, 10))
	require.NoError(t, err)
	require.True(t, report.Free())
	report, err = oldheights.Check(flatDB.DB(), iavlDB, pruningtypes.NewCustomPruningOptions(25, 10))
	require.NoError(t, err)
	require.Equal(t, oldheights.Range{First: 5, Last: 10}, report.Needed)

	_, err = oldheights.Check(flatDB.DB(), dbm.NewMemDB(), nothing)
	require.ErrorIs(t, err, oldheights.ErrEmpty)
	commit(t, iavl)
	_, err = oldheights.Check(flatDB.DB(), iavlDB, nothing)
	require.ErrorContains(t, err, "ends at 11")
}
