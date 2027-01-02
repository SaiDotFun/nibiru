package history

import (
	"bytes"
	"encoding/binary"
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
	must(t, batch.Set(LatestKey(), heightValue(delta.Height), nil))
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

func heightValue(height int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(height))
}

func setMeta(t testing.TB, db *pebble.DB, name string, height int64) {
	t.Helper()
	must(t, db.Set(flat.MetaKey(name), heightValue(height), pebble.NoSync))
}

func setOldest(t testing.TB, db *pebble.DB, height int64) {
	t.Helper()
	setMeta(t, db, "backfill/oldest", height)
}

// prune raises the cutoff, then deletes the records no reader needs.
func prune(t testing.TB, db *pebble.DB, cutoff int64) {
	t.Helper()
	setMeta(t, db, "prune/cutoff", cutoff)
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

// check compares every point read, the full scans and random ranges with the
// model.
func check(t testing.TB, rng *rand.Rand, r *Reader, want state) {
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
		var start, end []byte
		for i := 0; i < 20; i++ {
			for _, reverse := range []bool{false, true} {
				got := scan(t, r, store, start, end, reverse)
				exp := want.scan(store, start, end, reverse)
				if !reflect.DeepEqual(got, exp) {
					t.Fatalf("height %d scan %q [%x, %x) nil end %t reverse %t:\n got %v\nwant %v",
						r.Height(), store, start, end, end == nil, reverse, got, exp)
				}
			}
			start, end = bounds[rng.Intn(len(bounds))], bounds[rng.Intn(len(bounds))]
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
						store, key = "a", "a\x00" // changes in most blocks
					}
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
					check(t, rng, r, states[h])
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
			check(t, rng, pinned, states[3])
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

func TestReaderChecksCoverage(t *testing.T) {
	db := openMem(t)
	if r, err := NewReader(db, 0); err == nil {
		t.Fatalf("opened height %d without a committed height", r.Height())
	}
	// Absent oldest and cutoff heights count as 0.
	commit(t, db, flat.Delta{Height: 7})
	must(t, reader(t, db, 0).Close())

	for _, c := range []struct{ backfill, cutoff, oldest int64 }{
		{5, 0, 5}, {5, 3, 5}, {2, 3, 3}, {7, 3, 7},
	} {
		setMeta(t, db, "backfill/oldest", c.backfill)
		setMeta(t, db, "prune/cutoff", c.cutoff)
		must(t, reader(t, db, c.oldest).Close())
		if _, err := NewReader(db, c.oldest-1); !errors.Is(err, flat.ErrPruned) {
			t.Fatalf("%+v: below coverage: %v", c, err)
		}
	}
	setMeta(t, db, "backfill/oldest", 8)
	if _, err := NewReader(db, 7); !errors.Is(err, flat.ErrCorrupt) {
		t.Fatalf("oldest above tip: %v", err)
	}
	must(t, db.Set(flat.MetaKey("backfill/oldest"), []byte{1}, pebble.NoSync))
	if _, err := NewReader(db, 7); !errors.Is(err, flat.ErrCorrupt) {
		t.Fatalf("short height: %v", err)
	}
}

func TestCutoffRisesWhileReaderIsOpen(t *testing.T) {
	db := openMem(t)
	states := []state{{}, {"a": {"k": "1", "gone": "1"}}, {"a": {"k": "2"}}, {"a": {"k": "3"}}}
	for h := int64(1); h <= 3; h++ {
		commit(t, db, states[h].diff(states[h-1], h))
	}
	rng := rand.New(rand.NewSource(1))
	r := reader(t, db, 1)
	prune(t, db, 3)
	must(t, db.Compact([]byte{0}, []byte{0xff}, false))

	check(t, rng, r, states[1])
	must(t, r.Close())
	if _, err := NewReader(db, 1); !errors.Is(err, flat.ErrPruned) {
		t.Fatalf("new reader below the cutoff: %v", err)
	}
	r = reader(t, db, 3)
	check(t, rng, r, states[3])
	must(t, r.Close())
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

// The multistore may close a reader while a caller still holds an iterator.
func TestIteratorOutlivesReader(t *testing.T) {
	db := openMem(t)
	setOldest(t, db, 0)
	states := []state{{}, {"a": {"k": "1", "l": "1"}}, {"a": {"l": "2"}}, {}}
	for h := int64(1); h < 3; h++ {
		commit(t, db, states[h].diff(states[h-1], h))
	}
	r := reader(t, db, 1)
	it, err := r.Iterator("a", nil, nil, false)
	must(t, err)
	must(t, r.Close())
	commit(t, db, states[3].diff(states[2], 3))
	prune(t, db, 3)
	must(t, db.Compact([]byte{0}, []byte{0xff}, false))
	var got []string
	for ; it.Valid(); it.Next() {
		got = append(got, string(it.Key())+string(it.Value()))
	}
	must(t, it.Error())
	must(t, it.Close())
	if fmt.Sprint(got) != "[k1 l1]" {
		t.Fatalf("got %v", got)
	}
}

func TestCommitKeys(t *testing.T) {
	if got := string(LatestKey()); got != "\x05commit/latest" {
		t.Fatalf("latest key %q", got)
	}
	if got := string(CommitInfoKey(258)); got != "\x05commit/\x00\x00\x00\x00\x00\x00\x01\x02" {
		t.Fatalf("commit info key %q", got)
	}
}

// A price key changes in every block. Scans must seek past its records: the
// number of records visited cannot depend on how many there are.
func TestScanSeeksPastFrequentChanges(t *testing.T) {
	const tip = 5_000
	db := openMem(t)
	value := func(h int64) flat.Value {
		return flat.Value{Present: h > 0, Bytes: heightValue(h)}
	}
	for h := int64(1); h <= tip; h++ {
		delta := flat.StoreDelta{Store: "oracle"}
		for _, key := range []string{"btc", "eth", "nibi"} {
			delta.Changes = append(delta.Changes,
				flat.Change{Key: []byte(key), Old: value(h - 1), New: value(h)})
		}
		commit(t, db, flat.Delta{Height: h, Stores: []flat.StoreDelta{delta}})
	}
	must(t, db.Flush())
	for _, height := range []int64{1, tip / 2, tip - 1} {
		for _, reverse := range []bool{false, true} {
			r := reader(t, db, height)
			it, err := r.Iterator("oracle", nil, nil, reverse)
			must(t, err)
			count := 0
			for ; it.Valid(); it.Next() {
				if !bytes.Equal(it.Value(), heightValue(height)) {
					t.Fatalf("height %d: %s = %x", height, it.Key(), it.Value())
				}
				count++
			}
			stats := it.(*iterator).past.it.Stats()
			steps := stats.ForwardStepCount[pebble.InternalIterCall] +
				stats.ReverseStepCount[pebble.InternalIterCall]
			if count != 3 || steps > 100 {
				t.Errorf("height %d reverse %t: %d records, %d steps",
					height, reverse, count, steps)
			}
			must(t, it.Close())
			must(t, r.Close())
		}
	}
}

// BenchmarkRead reads a store of a million records, imported at height 1, after
// 1,000 blocks that each changed 1,000. The first 100 keys change every block,
// the others about once.
func BenchmarkRead(b *testing.B) {
	const keys, hot, tip, perBlock = 1_000_000, 100, 1_001, 1_000
	db, err := pebble.Open(b.TempDir(), &pebble.Options{})
	must(b, err)
	defer db.Close()
	rng := rand.New(rand.NewSource(1))
	name := func(i int) []byte { return []byte(fmt.Sprintf("balance/%020d", i)) }
	value := func(i, v int) flat.Value {
		return flat.Value{Present: true, Bytes: []byte(fmt.Sprintf("%0100d/%d", i, v))}
	}
	batch := db.NewBatch()
	for i := 0; i < keys; i++ {
		must(b, batch.Set(flat.LiveKey("bank", name(i)), value(i, 0).Bytes, nil))
	}
	must(b, batch.Commit(pebble.NoSync))
	must(b, batch.Close())
	setOldest(b, db, 1)
	version := make([]int, keys)
	for h := int64(2); h <= tip; h++ {
		picked := map[int]bool{}
		for i := 0; i < hot; i++ {
			picked[i] = true
		}
		for len(picked) < perBlock {
			picked[hot+rng.Intn(keys-hot)] = true
		}
		block := flat.StoreDelta{Store: "bank"}
		for i := range picked {
			version[i]++
			block.Changes = append(block.Changes, flat.Change{
				Key: name(i), Old: value(i, version[i]-1), New: value(i, version[i]),
			})
		}
		sort.Slice(block.Changes, func(i, j int) bool {
			return bytes.Compare(block.Changes[i].Key, block.Changes[j].Key) < 0
		})
		commit(b, db, flat.Delta{Height: h, Stores: []flat.StoreDelta{block}})
	}
	must(b, db.Flush())
	b.Logf("database size %d MB", db.Metrics().DiskSpaceUsage()>>20)

	for _, height := range []int64{tip, tip - 1, tip / 2, 1} {
		r := reader(b, db, height)
		for _, set := range []struct {
			name      string
			low, high int
		}{{"cold", hot, keys}, {"hot", 0, hot}} {
			label := fmt.Sprintf("back=%d/%s", tip-height, set.name)
			b.Run("get/"+label, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					got, err := r.Get("bank", name(set.low+rng.Intn(set.high-set.low)))
					must(b, err)
					if !got.Present {
						b.Fatal("missing record")
					}
				}
			})
			for _, reverse := range []bool{false, true} {
				b.Run(fmt.Sprintf("scan100/%s/reverse=%t", label, reverse), func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						start := set.low + rng.Intn(set.high-set.low-99)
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
		}
		must(b, r.Close())
	}
}
