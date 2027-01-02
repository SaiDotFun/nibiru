//go:build pebbledb

package iavlprune

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const last = 40

type state map[string]string // store/key -> value

// chain commits last random blocks to a real IAVL multistore. "bank2" shares a
// prefix with "bank", "idle" never changes after block 1 and "empty" has no key.
func chain(t *testing.T, db dbm.DB, valueSize int) (states []state) {
	t.Helper()
	store := rootmulti.NewStore(db, log.NewNopLogger())
	store.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	keys := map[string]*types.KVStoreKey{}
	for _, name := range []string{"bank", "bank2", "empty", "idle"} {
		keys[name] = types.NewKVStoreKey(name)
		store.MountStoreWithDB(keys[name], types.StoreTypeIAVL, nil)
	}
	require.NoError(t, store.LoadLatestVersion())
	rng := rand.New(rand.NewSource(1))
	states = []state{{}}
	for h := int64(1); h <= last; h++ {
		now := maps.Clone(states[h-1])
		set := func(name, key string) {
			value := make([]byte, valueSize)
			rng.Read(value)
			store.GetKVStore(keys[name]).Set([]byte(key), value)
			now[name+"/"+key] = string(value)
		}
		if h == 1 {
			set("idle", "key")
		}
		if h == last {
			set("bank", "last") // so that its root is new
		}
		for range rng.Intn(20) { // some blocks change nothing
			name, key := []string{"bank", "bank2"}[rng.Intn(2)], fmt.Sprintf("%03d", rng.Intn(100))
			if rng.Intn(4) == 0 {
				store.GetKVStore(keys[name]).Delete([]byte(key))
				delete(now, name+"/"+key)
			} else {
				set(name, key)
			}
		}
		require.Equal(t, h, store.Commit().Version)
		states = append(states, now)
	}
	return states
}

func copyDB(t *testing.T, src dbm.DB) dbm.DB {
	t.Helper()
	dst := dbm.NewMemDB()
	it, err := src.Iterator(nil, nil)
	require.NoError(t, err)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		require.NoError(t, dst.Set(it.Key(), it.Value()))
	}
	return dst
}

// requireKept reads every key of the heights oldest to newest from the raw
// nodes. If exact, no other node, root or commit info may be left.
func requireKept(t *testing.T, db dbm.DB, states []state, oldest, newest int64, exact bool) {
	t.Helper()
	want := map[string]bool{string(commitInfoKey(last)): true, "s/latest": true}
	for h := oldest; h <= newest; h++ {
		got := state{}
		bz, err := db.Get(commitInfoKey(h))
		require.NoError(t, err)
		var info types.CommitInfo
		require.NoError(t, info.Unmarshal(bz))
		require.Equal(t, h, info.Version)
		want[string(commitInfoKey(h))] = true
		for _, name := range []string{"bank", "bank2", "empty", "idle"} {
			root, err := db.Get(rootKey(name, h))
			require.NoError(t, err)
			require.NotNil(t, root, "store %s at height %d", name, h)
			want[string(rootKey(name, h))] = true
			var walk func(hash []byte)
			walk = func(hash []byte) {
				key := append(prefix(name, 'n'), hash...)
				want[string(key)] = true
				raw, err := db.Get(key)
				require.NoError(t, err)
				require.NotNil(t, raw, "store %s at height %d lacks node %X", name, h, hash)
				node, err := iavlnode.Decode(raw, hash)
				require.NoError(t, err)
				if node.Height == 0 {
					got[name+"/"+string(node.Key)] = string(node.Value)
					return
				}
				walk(node.Left)
				walk(node.Right)
			}
			if len(root) > 0 {
				walk(root)
			}
		}
		require.Equal(t, states[h], got, "height %d", h)
	}
	if !exact {
		return
	}
	it, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		key := string(it.Key())
		for _, name := range []string{"bank", "bank2", "empty", "idle"} {
			for _, kind := range []byte("fmo") { // the fast index, metadata and orphan records
				if p := string(prefix(name, kind)); len(key) >= len(p) && key[:len(p)] == p {
					want[key] = true
				}
			}
		}
		require.True(t, want[key], "left over: %q", key)
	}
}

func TestReleaseKeepsExactlyTheOtherHeights(t *testing.T) {
	source := dbm.NewMemDB()
	states := chain(t, source, 8)
	requireKept(t, source, states, 1, last, true)
	r := Releaser{DB: source}
	oldest, newest := int64(1), int64(last)
	from := int64(last + 2)
	for _, step := range []struct{ keep, cutoff int64 }{
		{last - 1, 0}, {last - 1, 5}, {30, 5}, {29, 6}, {29, 20}, {21, 20}, {20, 20},
	} {
		require.NoError(t, r.Above(t.Context(), step.keep, from, last))
		require.NoError(t, r.Below(t.Context(), step.cutoff))
		from, newest, oldest = step.keep, step.keep, max(step.cutoff, 1)
		requireKept(t, source, states, oldest, newest, true)
		got, err := OldestRoot(source)
		require.NoError(t, err)
		require.Equal(t, oldest, got)
		got, err = NewestRoot(source, last)
		require.NoError(t, err)
		require.Equal(t, newest, got)
	}
	require.EqualValues(t, last, rootmulti.GetLatestVersion(source))
	require.NoError(t, r.FastIndex(t.Context()))
	it, err := source.Iterator(prefix("bank", 'f'), prefix("bank", 'g'))
	require.NoError(t, err)
	defer it.Close()
	require.False(t, it.Valid())
	requireKept(t, source, states, oldest, newest, true)
}

var errKilled = errors.New("killed")

// dyingDB fails for good after some batches, as if the process had been killed.
type dyingDB struct {
	dbm.DB
	batches int
}

type dyingBatch struct {
	dbm.Batch
	db *dyingDB
}

func (db *dyingDB) NewBatch() dbm.Batch { return dyingBatch{db.DB.NewBatch(), db} }

func (b dyingBatch) Write() error {
	if b.db.batches == 0 {
		return errKilled
	}
	b.db.batches--
	return b.Batch.Write()
}

// A kill after any batch leaves the other heights whole, and the next call
// finishes the work without leaving a node behind.
func TestReleaseResumesAfterAKillAtEveryBatch(t *testing.T) {
	defer func(keys int) { batchKeys = keys }(batchKeys)
	batchKeys = 7
	source := dbm.NewMemDB()
	states := chain(t, source, 8)
	const cutoff, keep = 12, 25
	for name, call := range map[string]struct {
		run            func(context.Context, Releaser) error
		oldest, newest int64
	}{
		"above": {func(ctx context.Context, r Releaser) error { return r.Above(ctx, keep, last+2, last) }, 1, keep},
		"below": {func(ctx context.Context, r Releaser) error { return r.Below(ctx, cutoff) }, cutoff, last},
	} {
		t.Run(name, func(t *testing.T) {
			for batches := 0; ; batches++ {
				db := copyDB(t, source)
				err := call.run(t.Context(), Releaser{DB: &dyingDB{DB: db, batches: batches}})
				if err != nil {
					require.ErrorIs(t, err, errKilled)
				}
				requireKept(t, db, states, call.oldest, call.newest, false)
				require.NoError(t, call.run(t.Context(), Releaser{DB: db}))
				requireKept(t, db, states, call.oldest, call.newest, true)
				if err == nil {
					require.Greater(t, batches, 10)
					return
				}
			}
		})
	}
}

func TestReleaseStops(t *testing.T) {
	db := dbm.NewMemDB()
	states := chain(t, db, 8)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, Releaser{DB: db}.Above(ctx, 20, last+2, last), context.Canceled)
	requireKept(t, db, states, 1, 20, false)

	full := errors.New("low disk")
	r := Releaser{DB: db, BeforeWrite: func() error { return full }}
	require.ErrorIs(t, r.Below(t.Context(), 10), full)
	requireKept(t, db, states, 1, 20, false)

	// A damaged node is not deleted, and neither is anything that leads to it.
	root, err := db.Get(rootKey("bank", last))
	require.NoError(t, err)
	require.NoError(t, db.Set(append(prefix("bank", 'n'), root...), []byte("damaged")))
	require.ErrorContains(t, Releaser{DB: db}.Above(t.Context(), last-1, last+2, last), "does not match its hash")
	requireKept(t, db, states, 1, last-1, false)
}

// Releasing heights gives space back to the disk on both engines, while the
// database still serves the others.
func TestReleaseShrinksTheDatabase(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			db, err := dbm.NewDB("application", backend, dir)
			require.NoError(t, err)
			defer db.Close()
			states := chain(t, db, 16<<10)
			// An iterator used to find the bounds pins the old Pebble files.
			// All keys in this fixture fall within these explicit bounds.
			compact := func() { require.NoError(t, db.Compact([]byte{0}, []byte{0xff})) }
			size := func() (bytes int64) {
				require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
					if err != nil || !slices.Contains([]string{".sst", ".ldb"}, filepath.Ext(path)) {
						return err
					}
					info, err := entry.Info()
					if errors.Is(err, fs.ErrNotExist) {
						return nil // a compaction has just deleted it
					}
					if err == nil {
						bytes += info.Size()
					}
					return err
				}))
				return bytes
			}
			// Pebble removes obsolete files asynchronously after compaction.
			shrunk := func(before int64) int64 {
				t.Helper()
				compact()
				deadline := time.Now().Add(5 * time.Second)
				after := size()
				for after >= before*3/4 && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
					after = size()
				}
				require.Less(t, after, before*3/4)
				return after
			}
			compact()
			before := size()
			r := Releaser{DB: db}
			require.NoError(t, r.FastIndex(t.Context()))
			require.NoError(t, r.Above(t.Context(), 25, last+2, last))
			above := shrunk(before)
			require.NoError(t, r.Below(t.Context(), 20))
			shrunk(above)
			requireKept(t, db, states, 20, 25, true)
		})
	}
}

func TestAboveRestsOnlyForWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := dbm.NewMemDB()
		// A restart finds a root whose node was already deleted.
		require.NoError(t, db.Set(rootKey("bank", 2), make([]byte, hashSize)))
		limiter := rate.NewLimiter(500, 1)
		require.True(t, limiter.Allow())
		r := Releaser{DB: db, Limiter: limiter, BeforeWrite: func() error { time.Sleep(time.Millisecond); return nil }}
		start := time.Now()
		require.NoError(t, r.Above(t.Context(), 1, 2, 2))
		// Two milliseconds waiting for a token, one working and four resting.
		require.Equal(t, 7*time.Millisecond, time.Since(start))
	})
}

// Drop the in-memory position after every write, including a batch that
// ends between a node and its orphan record.
func TestExpiryRestartsAtEveryBatch(t *testing.T) {
	defer func(keys int) { batchKeys = keys }(batchKeys)
	batchKeys = 17
	src := dbm.NewMemDB()
	states := chain(t, src, 8)
	const cutoff = 30
	want := copyDB(t, src)
	require.NoError(t, Releaser{DB: want}.Below(t.Context(), cutoff))

	for turn := 0; ; turn++ {
		require.Less(t, turn, 500)
		db := &dyingDB{DB: src, batches: 1}
		done, err := new(Expiry).Step(t.Context(), Releaser{DB: db}, cutoff)
		require.NoError(t, err)
		requireKept(t, src, states, last, last, false)
		if done {
			require.Greater(t, turn, 10)
			break
		}
		require.Zero(t, db.batches)
	}
	requireKept(t, src, states, cutoff, last, true)
	require.Equal(t, contents(t, want), contents(t, src))
}

func contents(t *testing.T, db dbm.DB) map[string]string {
	t.Helper()
	it, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	got := map[string]string{}
	for ; it.Valid(); it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	return got
}

func TestExpiryRestartAcrossRootGap(t *testing.T) {
	db := dbm.NewMemDB()
	for h := int64(1); h <= 800; h++ {
		require.NoError(t, db.Set(commitInfoKey(h), []byte{1}))
	}
	for _, h := range []int64{1, 800} {
		require.NoError(t, db.Set(rootKey("bank", h), []byte{}))
	}
	r := Releaser{DB: db}
	done, err := new(Expiry).Step(t.Context(), r, 800)
	require.NoError(t, err)
	require.False(t, done)
	require.NoError(t, r.Below(t.Context(), 800))
	require.Equal(t, map[string]string{string(commitInfoKey(800)): "\x01", string(rootKey("bank", 800)): ""}, contents(t, db))
}

func TestExpiryRetriesFailedWriteAsCutoffRises(t *testing.T) {
	defer func(keys int) { batchKeys = keys }(batchKeys)
	batchKeys = 31
	src := dbm.NewMemDB()
	chain(t, src, 8)
	want := copyDB(t, src)
	require.NoError(t, Releaser{DB: want}.Below(t.Context(), 30))

	var expiry Expiry
	r := Releaser{DB: src}
	done, err := expiry.Step(t.Context(), r, 12)
	require.NoError(t, err)
	require.False(t, done)
	before := contents(t, src)
	full := errors.New("low disk")
	r.BeforeWrite = func() error { return full }
	done, err = expiry.Step(t.Context(), r, 20)
	require.ErrorIs(t, err, full)
	require.False(t, done)
	require.Equal(t, before, contents(t, src))
	r.BeforeWrite = nil
	for i := 0; !done; i++ {
		require.Less(t, i, 200)
		done, err = expiry.Step(t.Context(), r, 30)
		require.NoError(t, err)
	}
	require.Equal(t, contents(t, want), contents(t, src))
}

func TestExpiryLosesPositionAcrossGap(t *testing.T) {
	const tip = 1800
	source := dbm.NewMemDB()
	defer source.Close()
	store := rootmulti.NewStore(source, log.NewNopLogger())
	store.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	key := types.NewKVStoreKey("bank")
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	require.NoError(t, store.LoadLatestVersion())
	var prune []int64
	for h := int64(1); h <= tip; h++ {
		if h <= 2 {
			for i := range 600 {
				store.GetKVStore(key).Set([]byte(fmt.Sprint(i)), []byte{byte(h)})
			}
		}
		store.Commit()
		if h > 1 && h < tip {
			prune = append(prune, h)
		}
	}
	require.NoError(t, store.PruneStores(false, prune))
	want := copyDB(t, source)
	require.NoError(t, Releaser{DB: want}.Below(t.Context(), tip))
	for _, mode := range []string{"restart", "failed write", "restart every turn"} {
		t.Run(mode, func(t *testing.T) {
			db := copyDB(t, source)
			r := Releaser{DB: db}
			var expiry Expiry
			if mode != "restart every turn" {
				done, err := expiry.Step(t.Context(), r, 300)
				require.NoError(t, err)
				require.False(t, done)
				if mode == "restart" {
					expiry = Expiry{}
				} else {
					_, err = expiry.Step(t.Context(), Releaser{DB: &dyingDB{DB: db}}, tip)
					require.ErrorIs(t, err, errKilled)
				}
			}
			for turn := 0; ; turn++ {
				require.Less(t, turn, 12, "no progress across root gap")
				if mode == "restart every turn" {
					expiry = Expiry{}
				}
				done, err := expiry.Step(t.Context(), r, tip)
				require.NoError(t, err)
				if done {
					break
				}
			}
			require.Equal(t, len(contents(t, want)), len(contents(t, db)))
			require.Equal(t, contents(t, want), contents(t, db))
		})
	}
}
