package history

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// state maps store -> key -> value.
type state map[string]map[string]string

func (s state) clone() state {
	out := state{}
	for store, records := range s {
		out[store] = map[string]string{}
		for k, v := range records {
			out[store][k] = v
		}
	}
	return out
}

func (s state) value(store, key string) flat.Value {
	v, ok := s[store][key]
	if !ok {
		return flat.Value{}
	}
	return flat.Value{Present: true, Bytes: []byte(v)}
}

// diff is the net change from old to s.
func (s state) diff(old state, height int64) flat.Delta {
	delta := flat.Delta{Height: height}
	for _, store := range testStores {
		keys := map[string]bool{}
		for k := range old[store] {
			keys[k] = true
		}
		for k := range s[store] {
			keys[k] = true
		}
		changes := flat.StoreDelta{Store: store}
		for _, k := range sortedKeys(keys) {
			before, after := old.value(store, k), s.value(store, k)
			if !equal(before, after) {
				changes.Changes = append(changes.Changes,
					flat.Change{Key: []byte(k), Old: before, New: after})
			}
		}
		if len(changes.Changes) > 0 {
			delta.Stores = append(delta.Stores, changes)
		}
	}
	return delta
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Names and keys that are prefixes of each other or contain escape bytes.
var (
	testStores = []string{"a", "a\x00", "a\x00\x01", "ab"}
	testKeys   = []string{
		"", "\x00", "\x00\x00", "\x00\x01", "\x00\xff", "\x01", "a", "a\x00",
		"a\x00\x01", "a\x00\xff", "a\x01", "aa", "ab", "b", "\xff", "\xff\xff",
	}
)

func openMem(t testing.TB) *pebble.DB {
	t.Helper()
	db, err := pebble.Open("db", &pebble.Options{FS: vfs.NewMem()})
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// commit writes a block the way the multistore does.
func commit(t testing.TB, db *pebble.DB, delta flat.Delta) {
	t.Helper()
	batch := db.NewBatch()
	defer batch.Close()
	must(t, Append(batch, delta))
	must(t, SetTip(batch, delta.Height))
	for _, store := range delta.Stores {
		for _, c := range store.Changes {
			key := flat.LiveKey(store.Store, c.Key)
			if c.New.Present {
				must(t, batch.Set(key, c.New.Bytes, nil))
			} else {
				must(t, batch.Delete(key, nil))
			}
		}
	}
	must(t, batch.Commit(pebble.NoSync))
}

func setOldest(t testing.TB, db *pebble.DB, height int64) {
	t.Helper()
	batch := db.NewBatch()
	defer batch.Close()
	must(t, SetOldest(batch, height))
	must(t, batch.Commit(pebble.NoSync))
}

// prune raises the cutoff, then deletes the records no reader needs.
func prune(t testing.TB, db *pebble.DB, cutoff int64) {
	t.Helper()
	setOldest(t, db, cutoff)
	for h := int64(1); h <= cutoff; h++ {
		lower := flat.ChangedKey(h, "", nil)[:9]
		upper := flat.ChangedKey(h+1, "", nil)[:9]
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
		must(t, err)
		for it.First(); it.Valid(); it.Next() {
			store, key, err := flat.CutEscaped(it.Key()[9:])
			must(t, err)
			must(t, db.Delete(flat.HistoryKey(string(store), key, h), pebble.NoSync))
		}
		must(t, it.Close())
		must(t, db.DeleteRange(lower, upper, pebble.NoSync))
	}
}

func scan(t testing.TB, r *Reader, store string, start, end []byte, reverse bool) []string {
	t.Helper()
	it, err := r.Iterator(store, start, end, reverse)
	must(t, err)
	var got []string
	for ; it.Valid(); it.Next() {
		got = append(got, fmt.Sprintf("%x=%x", it.Key(), it.Value()))
	}
	must(t, it.Error())
	must(t, it.Close())
	return got
}

func (s state) scan(store string, start, end []byte, reverse bool) []string {
	var want []string
	for _, k := range sortedKeys(s[store]) {
		if bytes.Compare([]byte(k), start) < 0 ||
			(end != nil && bytes.Compare([]byte(k), end) >= 0) {
			continue
		}
		want = append(want, fmt.Sprintf("%x=%x", k, s[store][k]))
	}
	if reverse {
		for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
			want[i], want[j] = want[j], want[i]
		}
	}
	return want
}

// check compares every point read and a set of ranges with the model.
func check(t testing.TB, r *Reader, want state) {
	t.Helper()
	bounds := [][]byte{nil}
	for _, k := range testKeys {
		bounds = append(bounds, []byte(k))
	}
	for _, store := range testStores {
		for _, key := range testKeys {
			got, err := r.Get(store, []byte(key))
			must(t, err)
			if !equal(got, want.value(store, key)) {
				t.Fatalf("height %d get %q/%x: got %+v, want %+v",
					r.Height(), store, key, got, want.value(store, key))
			}
		}
		for _, start := range bounds {
			for _, end := range bounds {
				for _, reverse := range []bool{false, true} {
					got := scan(t, r, store, start, end, reverse)
					exp := want.scan(store, start, end, reverse)
					if !reflect.DeepEqual(got, exp) {
						t.Fatalf("height %d scan %q [%x, %x) nil end %t reverse %t:\n got %v\nwant %v",
							r.Height(), store, start, end, end == nil, reverse, got, exp)
					}
				}
			}
		}
	}
}

func reader(t testing.TB, db *pebble.DB, height int64) *Reader {
	t.Helper()
	r, err := NewReader(db, height)
	must(t, err)
	return r
}

func TestRandomHistoriesMatchModel(t *testing.T) {
	const tip = 25
	for seed := int64(0); seed < 6; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			db := openMem(t)
			setOldest(t, db, 0)
			states := []state{{}}
			var deltas []flat.Delta
			var pinned *Reader
			for h := int64(1); h <= tip; h++ {
				next := states[h-1].clone()
				// Some blocks are empty.
				for i := rng.Intn(12); i > 0; i-- {
					store := testStores[rng.Intn(len(testStores))]
					key := testKeys[rng.Intn(len(testKeys))]
					if rng.Intn(3) == 0 {
						delete(next[store], key)
						continue
					}
					if next[store] == nil {
						next[store] = map[string]string{}
					}
					// Short values repeat, and some are empty.
					next[store][key] = string(make([]byte, rng.Intn(4)))
				}
				delta := next.diff(states[h-1], h)
				commit(t, db, delta)
				states = append(states, next)
				deltas = append(deltas, delta)
				if h == tip/2 {
					pinned = reader(t, db, 3)
				}
			}

			verify := func(oldest int64) {
				t.Helper()
				for h := oldest; h <= tip; h++ {
					r := reader(t, db, h)
					check(t, r, states[h])
					delta, err := r.Delta()
					if h == oldest {
						if !errors.Is(err, flat.ErrPruned) {
							t.Fatalf("delta at oldest height: %v", err)
						}
					} else if must(t, err); !sameDelta(delta, deltas[h-1]) {
						t.Fatalf("delta %d: got %+v, want %+v", h, delta, deltas[h-1])
					}
					must(t, r.Close())
				}
				if _, err := NewReader(db, oldest-1); !errors.Is(err, flat.ErrPruned) {
					t.Fatalf("below coverage: %v", err)
				}
				if _, err := NewReader(db, tip+1); !errors.Is(err, flat.ErrFutureHeight) {
					t.Fatalf("above tip: %v", err)
				}
			}
			verify(0)
			prune(t, db, 10)
			verify(10)
			prune(t, db, tip)
			verify(tip)

			// Later blocks and pruning do not reach a pinned reader.
			check(t, pinned, states[3])
			must(t, pinned.Close())
		})
	}
}

func sameDelta(a, b flat.Delta) bool {
	if a.Height != b.Height || len(a.Stores) != len(b.Stores) {
		return false
	}
	for i := range a.Stores {
		x, y := a.Stores[i], b.Stores[i]
		if x.Store != y.Store || len(x.Changes) != len(y.Changes) {
			return false
		}
		for j := range x.Changes {
			c, d := x.Changes[j], y.Changes[j]
			if !bytes.Equal(c.Key, d.Key) || !equal(c.Old, d.Old) || !equal(c.New, d.New) {
				return false
			}
		}
	}
	return true
}

func TestReaderRequiresCoverage(t *testing.T) {
	db := openMem(t)
	if _, err := NewReader(db, 0); !errors.Is(err, flat.ErrPruned) {
		t.Fatalf("no coverage: %v", err)
	}
	// A restored snapshot has live state and a tip but no history below it.
	commit(t, db, flat.Delta{Height: 7})
	if _, err := NewReader(db, 7); !errors.Is(err, flat.ErrPruned) {
		t.Fatalf("no oldest height: %v", err)
	}
	setOldest(t, db, 7)
	must(t, reader(t, db, 7).Close())
	if _, err := NewReader(db, 6); !errors.Is(err, flat.ErrPruned) {
		t.Fatalf("below restore height: %v", err)
	}
	setOldest(t, db, 8)
	if _, err := NewReader(db, 7); !errors.Is(err, flat.ErrCorrupt) {
		t.Fatalf("oldest above tip: %v", err)
	}
}

func TestCorruptRecordsAreReported(t *testing.T) {
	db := openMem(t)
	setOldest(t, db, 0)
	val := func(s string) flat.Value { return flat.Value{Present: true, Bytes: []byte(s)} }
	key := []byte("k")
	one := func(h int64, old, new flat.Value) flat.Delta {
		return flat.Delta{Height: h, Stores: []flat.StoreDelta{{
			Store: "a", Changes: []flat.Change{{Key: key, Old: old, New: new}},
		}}}
	}
	commit(t, db, one(1, flat.Value{}, val("x")))
	commit(t, db, one(2, val("x"), val("y")))

	must(t, db.Set(flat.HistoryKey("a", key, 2), []byte{9}, pebble.NoSync))
	r := reader(t, db, 1)
	if _, err := r.Get("a", key); !errors.Is(err, flat.ErrCorrupt) {
		t.Fatalf("get: %v", err)
	}
	for _, reverse := range []bool{false, true} {
		it, err := r.Iterator("a", nil, nil, reverse)
		must(t, err)
		if it.Valid() || !errors.Is(it.Error(), flat.ErrCorrupt) {
			t.Fatalf("iterator reverse %t: valid %t, %v", reverse, it.Valid(), it.Error())
		}
		must(t, it.Close())
	}
	must(t, r.Close())

	must(t, db.Delete(flat.HistoryKey("a", key, 2), pebble.NoSync))
	r = reader(t, db, 2)
	if _, err := r.Delta(); !errors.Is(err, flat.ErrCorrupt) {
		t.Fatalf("dangling changed key: %v", err)
	}
	must(t, r.Close())
}

func TestAppendRejectsMalformedDeltas(t *testing.T) {
	db := openMem(t)
	change := func(key string) flat.Change {
		return flat.Change{Key: []byte(key), New: flat.Value{Present: true}}
	}
	for name, delta := range map[string]flat.Delta{
		"height":    {},
		"stores":    {Height: 1, Stores: []flat.StoreDelta{{Store: "b"}, {Store: "a"}}},
		"duplicate": {Height: 1, Stores: []flat.StoreDelta{{Store: "a", Changes: []flat.Change{change("k"), change("k")}}}},
		"unchanged": {Height: 1, Stores: []flat.StoreDelta{{Store: "a", Changes: []flat.Change{{Key: []byte("k")}}}}},
	} {
		batch := db.NewBatch()
		if err := Append(batch, delta); err == nil {
			t.Errorf("%s: accepted", name)
		}
		must(t, batch.Close())
	}
}

// BenchmarkRead measures a store of 100,000 keys where each of 1,000 blocks
// changed 100, at the tip and at increasing distance from it.
func BenchmarkRead(b *testing.B) {
	const keys, tip, perBlock = 100_000, 1_000, 100
	db, err := pebble.Open(b.TempDir(), &pebble.Options{})
	must(b, err)
	defer db.Close()
	setOldest(b, db, 0)
	rng := rand.New(rand.NewSource(1))
	name := func(i int) []byte { return []byte(fmt.Sprintf("balance/%020d", i)) }
	version := make([]int, keys)
	value := func(i, v int) flat.Value {
		return flat.Value{Present: true, Bytes: []byte(fmt.Sprintf("%0100d/%d", i, v))}
	}
	genesis := flat.StoreDelta{Store: "bank"}
	for i := 0; i < keys; i++ {
		genesis.Changes = append(genesis.Changes, flat.Change{Key: name(i), New: value(i, 0)})
	}
	commit(b, db, flat.Delta{Height: 1, Stores: []flat.StoreDelta{genesis}})
	for h := int64(2); h <= tip; h++ {
		picked := rng.Perm(keys)[:perBlock]
		sort.Ints(picked)
		block := flat.StoreDelta{Store: "bank"}
		for _, i := range picked {
			version[i]++
			block.Changes = append(block.Changes, flat.Change{
				Key: name(i), Old: value(i, version[i]-1), New: value(i, version[i]),
			})
		}
		commit(b, db, flat.Delta{Height: h, Stores: []flat.StoreDelta{block}})
	}
	must(b, db.Flush())

	for _, height := range []int64{tip, tip - 1, tip / 2, 1} {
		r := reader(b, db, height)
		b.Run(fmt.Sprintf("get/height=%d", height), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, err := r.Get("bank", name(rng.Intn(keys)))
				must(b, err)
			}
		})
		for _, reverse := range []bool{false, true} {
			b.Run(fmt.Sprintf("scan100/height=%d/reverse=%t", height, reverse), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					start := rng.Intn(keys - 100)
					got := 0
					it, err := r.Iterator("bank", name(start), name(start+100), reverse)
					must(b, err)
					for ; it.Valid(); it.Next() {
						got++
					}
					must(b, it.Error())
					must(b, it.Close())
					if got != 100 {
						b.Fatalf("scanned %d records", got)
					}
				}
			})
		}
		must(b, r.Close())
	}
}
