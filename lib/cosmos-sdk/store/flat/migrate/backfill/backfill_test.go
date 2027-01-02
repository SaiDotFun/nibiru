package backfill

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type state map[string]string // store/key -> value

// chain commits random blocks to an IAVL multistore and keeps its own copy of
// the state after each one.
type chain struct {
	t      *testing.T
	rng    *rand.Rand
	db     dbm.DB
	rs     *rootmulti.Store
	keys   map[string]*types.KVStoreKey
	states []state // by height, 0 is empty
}

func newChain(t *testing.T, seed int64) *chain {
	c := &chain{
		t: t, rng: rand.New(rand.NewSource(seed)), db: dbm.NewMemDB(), states: []state{{}},
	}
	c.open(nil, "bank", "idle", "wasm")
	return c
}

func (c *chain) open(upgrades *types.StoreUpgrades, stores ...string) {
	c.rs = rootmulti.NewStore(c.db, log.NewNopLogger())
	c.rs.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	c.keys = map[string]*types.KVStoreKey{}
	for _, name := range stores {
		c.keys[name] = types.NewKVStoreKey(name)
		c.rs.MountStoreWithDB(c.keys[name], types.StoreTypeIAVL, nil)
	}
	c.rs.MountStoreWithDB(types.NewMemoryStoreKey("mem"), types.StoreTypeMemory, nil)
	require.NoError(c.t, c.rs.LoadLatestVersionAndUpgrade(upgrades))
}

func (c *chain) tip() int64 { return int64(len(c.states)) - 1 }

func (c *chain) set(st state, store, key, value string) {
	c.rs.GetKVStore(c.keys[store]).Set([]byte(key), []byte(value))
	st[store+"/"+key] = value
}

func (c *chain) delete(st state, store, key string) {
	c.rs.GetKVStore(c.keys[store]).Delete([]byte(key))
	delete(st, store+"/"+key)
}

// block commits write's changes on top of the current state.
func (c *chain) block(write func(st state)) {
	st := maps.Clone(c.states[c.tip()])
	write(st)
	c.states = append(c.states, st)
	require.Equal(c.t, c.tip(), c.rs.Commit().Version)
}

func (c *chain) randomBlocks(n int, stores ...string) {
	for range n {
		c.block(func(st state) {
			for range c.rng.Intn(20) { // Some blocks change nothing.
				store := stores[c.rng.Intn(len(stores))]
				key := fmt.Sprintf("%03d", c.rng.Intn(300))
				if c.rng.Intn(4) == 0 {
					c.delete(st, store, key)
				} else {
					// Few distinct values, so some writes change nothing.
					c.set(st, store, key, "vvv"[:c.rng.Intn(4)])
				}
			}
		})
	}
}

// expected lists the records for the changes in (oldest, tip].
func (c *chain) expected(oldest, tip int64) map[string]string {
	want := map[string]string{}
	add := func(h int64, id string, old flat.Value) {
		store, key, _ := bytes.Cut([]byte(id), []byte("/"))
		want[string(flat.HistoryKey(string(store), key, h))] = string(flat.EncodeValue(old))
		want[string(flat.ChangedKey(h, string(store), key))] = ""
	}
	for h := tip; h > oldest; h-- {
		before, after := c.states[h-1], c.states[h]
		for id, v := range before {
			if now, ok := after[id]; !ok || now != v {
				add(h, id, flat.Value{Present: true, Bytes: []byte(v)})
			}
		}
		for id := range after {
			if _, ok := before[id]; !ok {
				add(h, id, flat.Value{})
			}
		}
	}
	return want
}

// requireHistory checks that dst holds exactly the expected records above its
// published height, and returns that height.
func (c *chain) requireHistory(dst *pebble.DB, tip int64) int64 {
	c.t.Helper()
	oldest, found, err := Oldest(dst)
	require.NoError(c.t, err)
	require.True(c.t, found)
	got := map[string]string{}
	it, err := dst.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSHistory}, UpperBound: []byte{flat.NSChanged + 1},
	})
	require.NoError(c.t, err)
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		height := k[len(k)-8:]
		if k[0] == flat.NSChanged {
			height = k[1:9]
		}
		if int64(binary.BigEndian.Uint64(height)) > oldest {
			got[string(k)] = string(it.Value())
		}
	}
	require.NoError(c.t, errors.Join(it.Error(), it.Close()))
	want := c.expected(oldest, tip)
	if !maps.Equal(want, got) { // require.Equal would print megabytes.
		c.t.Fatalf("history above %d differs: want %d records, got %d", oldest, len(want), len(got))
	}
	for h := oldest; h < tip; h++ {
		want, err := c.db.Get([]byte(fmt.Sprintf("s/%d", h)))
		require.NoError(c.t, err)
		got, closer, err := dst.Get(history.CommitInfoKey(h))
		require.NoError(c.t, err)
		require.Equal(c.t, want, got)
		require.NoError(c.t, closer.Close())
	}
	return oldest
}

func openDest(t *testing.T, fs vfs.FS) *pebble.DB {
	db, err := pebble.Open("flat", &pebble.Options{FS: fs})
	require.NoError(t, err)
	return db
}

func setMeta(t *testing.T, db *pebble.DB, key []byte, height int64) {
	value := binary.BigEndian.AppendUint64(nil, uint64(height))
	require.NoError(t, db.Set(key, value, pebble.Sync))
}

func newDest(t *testing.T, tip int64) *pebble.DB {
	db := openDest(t, vfs.NewMem())
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	setMeta(t, db, OldestKey(), tip)
	return db
}

// upgradedChain has store additions, a rename that moves more than one write
// batch, and a deletion.
func upgradedChain(t *testing.T) *chain {
	c := newChain(t, 1)
	c.randomBlocks(70, "bank", "wasm")
	c.block(func(st state) {
		for i := range 3000 {
			c.set(st, "wasm", fmt.Sprintf("code/%d", i), string(make([]byte, 2<<10)))
		}
	})
	c.randomBlocks(20, "bank", "wasm")

	c.open(&types.StoreUpgrades{
		Added:   []string{"gov"},
		Renamed: []types.StoreRename{{OldKey: "wasm", NewKey: "wasm2"}},
	}, "bank", "gov", "idle", "wasm2")
	c.block(func(st state) {
		for id, v := range maps.Clone(st) {
			if key, ok := bytes.CutPrefix([]byte(id), []byte("wasm/")); ok {
				delete(st, id)
				st["wasm2/"+string(key)] = v
			}
		}
	})
	c.randomBlocks(50, "bank", "gov", "wasm2")

	c.open(&types.StoreUpgrades{Deleted: []string{"bank"}}, "bank", "gov", "idle", "wasm2")
	c.block(func(st state) {
		maps.DeleteFunc(st, func(id, _ string) bool { return id[:5] == "bank/" })
	})
	c.open(nil, "gov", "idle", "wasm2")
	c.randomBlocks(50, "gov", "wasm2")
	return c
}

func TestRunMatchesCommittedStates(t *testing.T) {
	c := upgradedChain(t)
	for _, workers := range []int{0, 1, 4} {
		dst := newDest(t, c.tip())
		var last Progress
		require.NoError(t, Run(context.Background(), Config{
			Source: c.db, Dest: dst, Workers: workers,
			OnPublish: func(p Progress) {
				require.Equal(t, p.Oldest, c.requireHistory(dst, c.tip()))
				last = p
			},
		}))
		require.EqualValues(t, 1, c.requireHistory(dst, c.tip()))
		require.EqualValues(t, 1, last.Oldest)
		require.EqualValues(t, len(c.expected(1, c.tip()))/2, last.Records)
	}
}

// One height removes bank and adds gov, which the next height removes again.
func TestStoreAddedAndRemovedBetweenHeights(t *testing.T) {
	c := newChain(t, 9)
	c.randomBlocks(5, "bank", "wasm")
	c.block(func(st state) { c.set(st, "bank", "kept", "1") })

	c.open(&types.StoreUpgrades{Added: []string{"gov"}, Deleted: []string{"bank"}},
		"bank", "gov", "idle", "wasm")
	c.block(func(st state) {
		maps.DeleteFunc(st, func(id, _ string) bool { return id[:5] == "bank/" })
		c.set(st, "gov", "proposal", "")
	})
	swap := c.tip()

	c.open(&types.StoreUpgrades{Deleted: []string{"gov"}}, "gov", "idle", "wasm")
	c.block(func(st state) { delete(st, "gov/proposal") })
	c.open(nil, "idle", "wasm")
	c.randomBlocks(5, "wasm")

	dst := newDest(t, c.tip())
	require.NoError(t, Run(context.Background(), Config{Source: c.db, Dest: dst}))
	require.EqualValues(t, 1, c.requireHistory(dst, c.tip()))
	for _, want := range []struct {
		store, key string
		height     int64
		old        flat.Value
	}{
		{"bank", "kept", swap, flat.Value{Present: true, Bytes: []byte("1")}},
		{"gov", "proposal", swap, flat.Value{}},
		{"gov", "proposal", swap + 1, flat.Value{Present: true}},
	} {
		got, closer, err := dst.Get(flat.HistoryKey(want.store, []byte(want.key), want.height))
		require.NoError(t, err)
		require.Equal(t, flat.EncodeValue(want.old), got)
		require.NoError(t, closer.Close())
	}
}

// Queries see every backfilled height through the flat store's own reader.
func TestReaderServesBackfilledHeights(t *testing.T) {
	c := newChain(t, 10)
	c.randomBlocks(150, "bank", "wasm")
	dst := newDest(t, c.tip())
	setMeta(t, dst, history.LatestKey(), c.tip())
	for id, v := range c.states[c.tip()] {
		store, key, _ := strings.Cut(id, "/")
		require.NoError(t, dst.Set(flat.LiveKey(store, []byte(key)), []byte(v), pebble.NoSync))
	}
	_, err := history.NewReader(dst, 1)
	require.ErrorIs(t, err, flat.ErrPruned)
	require.NoError(t, Run(context.Background(), Config{Source: c.db, Dest: dst, Workers: 2}))
	for h := int64(1); h <= c.tip(); h++ {
		r, err := history.NewReader(dst, h)
		require.NoError(t, err)
		got := state{}
		for _, store := range []string{"bank", "idle", "wasm"} {
			it, err := r.Iterator(store, nil, nil, false)
			require.NoError(t, err)
			for ; it.Valid(); it.Next() {
				got[store+"/"+string(it.Key())] = string(it.Value())
			}
			require.NoError(t, errors.Join(it.Error(), it.Close()))
		}
		require.NoError(t, r.Close())
		require.Equal(t, c.states[h], got, "height %d", h)
	}
}

func TestRunNeedsLiveImport(t *testing.T) {
	db := openDest(t, vfs.NewMem())
	defer db.Close()
	require.ErrorContains(t, Run(context.Background(), Config{Dest: db}), "live import")
}

type sourceFunc func([]byte) ([]byte, error)

func (f sourceFunc) Get(key []byte) ([]byte, error) { return f(key) }

// Power is lost right after the first publication, then at random source reads.
// Only synced bytes survive, and they must include every publication reported
// before the cut.
func TestRunResumesAfterCrash(t *testing.T) {
	c := upgradedChain(t)
	rng := rand.New(rand.NewSource(2))
	fs := vfs.NewStrictMem()
	dst := openDest(t, fs)
	setMeta(t, dst, OldestKey(), c.tip())
	require.NoError(t, dst.Flush())
	dir, err := fs.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, errors.Join(dir.Sync(), dir.Close()))

	published, crashes, resumed := c.tip(), 0, 0
	for {
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		cut := false
		cutPower := func() {
			cut = true
			fs.SetIgnoreSyncs(true)
			cancel()
		}
		// The budget grows so that later runs finish.
		left := 500 + rng.Intn(5000*(crashes+1))
		err := Run(ctx, Config{
			Dest: dst, Workers: 3,
			Source: sourceFunc(func(key []byte) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				if left--; left == 0 && crashes > 0 && !cut {
					cutPower()
				}
				return c.db.Get(key)
			}),
			OnPublish: func(p Progress) {
				mu.Lock()
				defer mu.Unlock()
				if cut {
					return
				}
				published = p.Oldest
				if crashes == 0 {
					cutPower()
				}
			},
		})
		cancel()
		if !cut {
			require.NoError(t, err)
			break
		}
		if err != nil { // The work left at the cut may all have been in memory.
			require.ErrorIs(t, err, context.Canceled)
		}
		crashes++
		_ = dst.Close()
		fs.ResetToSyncedState()
		fs.SetIgnoreSyncs(false)
		dst = openDest(t, fs)
		oldest := c.requireHistory(dst, c.tip())
		require.LessOrEqual(t, oldest, published, "lost a publication")
		if 1 < oldest && oldest < c.tip() {
			resumed++
		}
	}
	t.Logf("crashes=%d resumed=%d", crashes, resumed)
	require.Positive(t, resumed)
	require.EqualValues(t, 1, c.requireHistory(dst, c.tip()))
	require.NoError(t, dst.Close())
}

func TestRunStopsAtMovingCutoff(t *testing.T) {
	c := newChain(t, 3)
	c.randomBlocks(400, "bank", "wasm")
	dst := newDest(t, c.tip())
	setMeta(t, dst, cutoffKey(), 10)
	cutoff := int64(10)
	require.NoError(t, Run(context.Background(), Config{
		Source: c.db, Dest: dst, Workers: 2,
		OnPublish: func(Progress) {
			cutoff += 60
			setMeta(t, dst, cutoffKey(), cutoff)
		},
	}))
	oldest := c.requireHistory(dst, c.tip())
	require.LessOrEqual(t, oldest, cutoff)
	require.Greater(t, oldest, int64(10), "ignored the raised cutoff")

	require.NoError(t, Run(context.Background(), Config{
		Source: sourceFunc(func([]byte) ([]byte, error) {
			return nil, errors.New("nothing is left to read")
		}),
		Dest: dst,
	}))
}

func heights(from, to int64) (out []int64) {
	for h := from; h <= to; h++ {
		out = append(out, h)
	}
	return out
}

func TestRunStopsWhereSourceIsPruned(t *testing.T) {
	c := newChain(t, 4)
	c.randomBlocks(200, "bank", "wasm")
	// Height 100 changes both stores, so 101 cannot be derived without it.
	require.NoError(t, c.rs.PruneStores(false, heights(1, 100)))
	dst := newDest(t, c.tip())
	err := Run(context.Background(), Config{Source: c.db, Dest: dst, Workers: 2})
	require.ErrorIs(t, err, ErrSourcePruned)
	oldest := c.requireHistory(dst, c.tip())
	// Heights whose changes the remaining nodes still prove are kept.
	require.InDelta(t, 101, oldest, 3)
}

// The source has no height below 101, but the cutoff rises to 150 while that
// span runs, so all that queries can read is covered.
func TestRunSucceedsIfCutoffPassesTheMissingHeight(t *testing.T) {
	c := newChain(t, 4)
	c.randomBlocks(200, "bank", "wasm")
	require.NoError(t, c.rs.PruneStores(false, heights(1, 100)))
	dst := newDest(t, c.tip())
	missing := false
	require.NoError(t, Run(context.Background(), Config{
		Source: sourceFunc(func(key []byte) ([]byte, error) {
			value, err := c.db.Get(key)
			if value == nil && !missing {
				missing = true
				setMeta(t, dst, cutoffKey(), 150)
			}
			return value, err
		}),
		Dest: dst, Workers: 1,
	}))
	require.True(t, missing)
	oldest, err := OldestReadable(dst)
	require.NoError(t, err)
	require.EqualValues(t, 150, oldest)
}

// The node keeps committing and pruning its IAVL store during the run.
func TestRunBesideLiveNode(t *testing.T) {
	c := newChain(t, 5)
	c.randomBlocks(400, "bank", "wasm")
	tip := c.tip()
	dst := newDest(t, tip)
	started, finished := make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		finished <- Run(context.Background(), Config{
			Source: sourceFunc(func(key []byte) ([]byte, error) {
				once.Do(func() { close(started) })
				return c.db.Get(key)
			}),
			Dest: dst, Workers: 3, Limiter: rate.NewLimiter(50_000, 100),
		})
	}()
	<-started
	for h := int64(1); h < 300; h += 10 {
		c.randomBlocks(2, "bank", "wasm")
		require.NoError(t, c.rs.PruneStores(false, heights(h, h+9)))
	}
	require.ErrorIs(t, <-finished, ErrSourcePruned)
	require.Less(t, c.requireHistory(dst, tip), tip)
}

func TestRunRejectsDamagedSource(t *testing.T) {
	c := newChain(t, 6)
	c.randomBlocks(200, "bank", "wasm")
	target := []byte("s/k:bank/n")
	for name, damage := range map[string]func([]byte) []byte{
		"missing":   func([]byte) []byte { return nil },
		"truncated": func(bz []byte) []byte { return bz[:len(bz)-1] },
		"extended":  func(bz []byte) []byte { return append(bytes.Clone(bz), 0) },
		"flipped": func(bz []byte) []byte {
			bz = bytes.Clone(bz)
			bz[len(bz)-1] ^= 1
			return bz
		},
	} {
		t.Run(name, func(t *testing.T) {
			dst := newDest(t, c.tip())
			var mu sync.Mutex
			reads := 0
			var bad []byte
			err := Run(context.Background(), Config{
				Dest: dst, Workers: 2,
				Source: sourceFunc(func(key []byte) ([]byte, error) {
					bz, err := c.db.Get(key)
					mu.Lock()
					defer mu.Unlock()
					if bytes.HasPrefix(key, target) {
						if reads++; reads == 900 {
							bad = bytes.Clone(key)
						}
					}
					if bad != nil && bytes.Equal(key, bad) {
						return damage(bz), err
					}
					return bz, err
				}),
			})
			require.ErrorIs(t, err, flat.ErrCorrupt)
			require.Greater(t, c.requireHistory(dst, c.tip()), int64(1))
		})
	}
}

func TestUnchangedSubtreesAreNotRead(t *testing.T) {
	c := newChain(t, 7)
	c.block(func(st state) {
		for i := range 20_000 {
			c.set(st, "bank", fmt.Sprintf("%05d", i), "a")
		}
	})
	c.block(func(st state) { c.set(st, "bank", "12345", "b") })
	dst := newDest(t, c.tip())
	var got Progress
	require.NoError(t, Run(context.Background(), Config{
		Source: c.db, Dest: dst, OnPublish: func(p Progress) { got = p },
	}))
	c.requireHistory(dst, c.tip())
	require.EqualValues(t, 1, got.Records)
	// Two commit records plus one path of about 15 nodes in each tree.
	require.Less(t, got.Lookups, int64(45))
}

func TestLimiterBoundsIO(t *testing.T) {
	c := newChain(t, 8)
	c.randomBlocks(40, "bank")
	dst := newDest(t, c.tip())
	const perSecond = 5000
	var got Progress
	start := time.Now()
	require.NoError(t, Run(context.Background(), Config{
		Source: c.db, Dest: dst, Workers: 4,
		Limiter:   rate.NewLimiter(perSecond, 1),
		OnPublish: func(p Progress) { got = p },
	}))
	want := time.Duration(got.Lookups+got.Records-1) * time.Second / perSecond
	require.GreaterOrEqual(t, time.Since(start), want*9/10)
}

// The changes of each block turn the state before it into the state after it.
func TestDifferMatchesCommittedStates(t *testing.T) {
	c := upgradedChain(t)
	differ, err := NewDiffer(c.db, nil)
	require.NoError(t, err)
	for h := int64(2); h <= c.tip(); h++ {
		got, last := maps.Clone(c.states[h-1]), ""
		require.NoError(t, differ.Changes(t.Context(), h, func(store string, key []byte, before, after flat.Value) error {
			name := store + "/" + string(key)
			require.Less(t, last, store+"\x00"+string(key), "order")
			last = store + "\x00" + string(key)
			old, ok := got[name]
			require.Equal(t, ok, before.Present, name)
			require.Equal(t, old, string(before.Bytes), name)
			require.NotEqual(t, before, after, name)
			if after.Present {
				got[name] = string(after.Bytes)
			} else {
				delete(got, name)
			}
			return nil
		}))
		require.Equal(t, c.states[h], got, "height %d", h)
	}
	planted := errors.New("planted")
	require.ErrorIs(t, differ.Changes(t.Context(), 2, func(string, []byte, flat.Value, flat.Value) error { return planted }), planted)
	none := func(string, []byte, flat.Value, flat.Value) error { return nil }
	require.ErrorIs(t, differ.Changes(t.Context(), 1, none), ErrSourcePruned)
	require.ErrorIs(t, differ.Changes(t.Context(), c.tip()+1, none), ErrSourcePruned)
}
