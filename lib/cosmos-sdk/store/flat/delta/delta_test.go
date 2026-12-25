package delta

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// state is the model: store -> key -> value for every live record.
type state map[string]map[string]string

func (s state) clone() state {
	out := state{}
	for name, records := range s {
		out[name] = maps.Clone(records)
	}
	return out
}

func (s state) set(store, key, value string) {
	if s[store] == nil {
		s[store] = map[string]string{}
	}
	s[store][key] = value
}

// diff is the expected delta between two states, computed without the writes.
func diff(height int64, before, after state) flat.Delta {
	out := flat.Delta{Height: height}
	names := map[string]bool{}
	for name := range before {
		names[name] = true
	}
	for name := range after {
		names[name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		keys := map[string]bool{}
		for key := range before[name] {
			keys[key] = true
		}
		for key := range after[name] {
			keys[key] = true
		}
		var changes []flat.Change
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			old, hadOld := before[name][key]
			val, hasNew := after[name][key]
			if hadOld != hasNew || old != val {
				changes = append(changes, flat.Change{
					Key: []byte(key), Old: value(old, hadOld), New: value(val, hasNew),
				})
			}
		}
		if changes != nil {
			out.Stores = append(out.Stores, flat.StoreDelta{Store: name, Changes: changes})
		}
	}
	return out
}

func value(s string, present bool) flat.Value {
	if !present {
		return flat.Value{}
	}
	return flat.Value{Present: true, Bytes: []byte(s)}
}

// committed serves a state and counts point reads per key.
type committed struct {
	height int64
	state  state
	mu     sync.Mutex
	reads  map[string]int
	fail   error
}

func newCommitted(height int64, s state) *committed {
	return &committed{height: height, state: s, reads: map[string]int{}}
}

func (c *committed) Height() int64 { return c.height }
func (c *committed) Close() error  { return nil }

func (c *committed) Get(store string, key []byte) (flat.Value, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail != nil {
		return flat.Value{}, c.fail
	}
	c.reads[store+"/"+string(key)]++
	v, ok := c.state[store][string(key)]
	return value(v, ok), nil
}

func (c *committed) Iterator(store string, start, end []byte, reverse bool) (flat.Iterator, error) {
	return &sliceIterator{records: records(c.state[store], start, end, reverse), err: c.fail}, nil
}

type record struct{ key, value string }

func records(m map[string]string, start, end []byte, reverse bool) []record {
	var out []record
	for _, key := range slices.Sorted(maps.Keys(m)) {
		if (start == nil || key >= string(start)) && (end == nil || key < string(end)) {
			out = append(out, record{key, m[key]})
		}
	}
	if reverse {
		slices.Reverse(out)
	}
	return out
}

type sliceIterator struct {
	records []record
	err     error
}

func (it *sliceIterator) Valid() bool   { return it.err == nil && len(it.records) > 0 }
func (it *sliceIterator) Next()         { it.records = it.records[1:] }
func (it *sliceIterator) Key() []byte   { return []byte(it.records[0].key) }
func (it *sliceIterator) Value() []byte { return []byte(it.records[0].value) }
func (it *sliceIterator) Error() error  { return it.err }
func (it *sliceIterator) Close() error  { return nil }

func collect(t testing.TB, it flat.Iterator, err error) []record {
	t.Helper()
	require.NoError(t, err)
	var out []record
	for ; it.Valid(); it.Next() {
		out = append(out, record{string(it.Key()), string(it.Value())})
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	return out
}

// requireDelta compares by content, so nil and empty Bytes are the same.
func requireDelta(t testing.TB, want, got flat.Delta) {
	t.Helper()
	require.Equal(t, format(want), format(got))
}

func format(d flat.Delta) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "height %d\n", d.Height)
	for _, s := range d.Stores {
		for _, c := range s.Changes {
			fmt.Fprintf(&b, "%s/%x: %t %x -> %t %x\n",
				s.Store, c.Key, c.Old.Present, c.Old.Bytes, c.New.Present, c.New.Bytes)
		}
	}
	return b.String()
}

// kvStore puts a Block under the SDK's cache stores.
type kvStore struct {
	types.KVStore // iterators are not used
	block         *Block
	name          string
}

func (s kvStore) GetStoreType() types.StoreType { return types.StoreTypeDB }
func (s kvStore) Set(key, value []byte)         { s.block.Set(s.name, key, value) }
func (s kvStore) Delete(key []byte)             { s.block.Delete(s.name, key) }
func (s kvStore) CacheWrap() types.CacheWrap    { return cachekv.NewStore(s) }
func (s kvStore) CacheWrapWithTrace(io.Writer, types.TraceContext) types.CacheWrap {
	return s.CacheWrap()
}

func (s kvStore) Get(key []byte) []byte {
	v, err := s.block.Get(s.name, key)
	if err != nil {
		panic(err)
	}
	if !v.Present {
		return nil
	}
	return append([]byte{}, v.Bytes...)
}

func TestNetChanges(t *testing.T) {
	base := state{"bank": {"a": "100", "b": "50", "empty": "", "gone": "x"}}
	r := newCommitted(100, base)
	b := NewBlock(r)

	b.Set("bank", []byte("b"), []byte("60"))
	b.Set("bank", []byte("a"), []byte("95"))
	b.Set("bank", []byte("a"), []byte("90"))
	b.Delete("bank", []byte("gone"))
	b.Delete("bank", []byte("empty")) // present and empty is not absent
	b.Set("bank", []byte("new-empty"), nil)
	b.Set("evm", []byte("a"), []byte("other store"))
	// No net change: created then deleted, deleted then restored, same value.
	b.Set("bank", []byte("temp"), []byte("1"))
	b.Delete("bank", []byte("temp"))
	b.Delete("acc", []byte("never-existed"))

	want := base.clone()
	want.set("bank", "a", "90")
	want.set("bank", "b", "60")
	want.set("bank", "new-empty", "")
	want.set("evm", "a", "other store")
	delete(want["bank"], "gone")
	delete(want["bank"], "empty")

	got, err := b.Prepare(101)
	require.NoError(t, err)
	requireDelta(t, diff(101, base, want), got)
	require.Len(t, got.Stores, 2, "stores without a net change are left out")

	b.Set("bank", []byte("gone"), []byte("x"))
	want.set("bank", "gone", "x")
	got, err = b.Prepare(101)
	require.NoError(t, err)
	requireDelta(t, diff(101, base, want), got)
}

func TestPrepareReusesResult(t *testing.T) {
	r := newCommitted(7, state{"bank": {"a": "1"}})
	b := NewBlock(r)
	b.Set("bank", []byte("a"), []byte("2"))
	first, err := b.Prepare(8)
	require.NoError(t, err)
	r.fail = errors.New("no more reads")
	second, err := b.Prepare(8)
	require.NoError(t, err)
	require.Same(t, &first.Stores[0], &second.Stores[0])

	// Overwriting a key that was already prepared needs no read either, and
	// leaves the delta handed out before unchanged.
	b.Set("bank", []byte("a"), []byte("3"))
	third, err := b.Prepare(8)
	require.NoError(t, err)
	require.Equal(t, "3", string(third.Stores[0].Changes[0].New.Bytes))
	require.Equal(t, "1", string(third.Stores[0].Changes[0].Old.Bytes))
	require.Equal(t, "2", string(first.Stores[0].Changes[0].New.Bytes))
}

func TestPrepareEmptyAndHeight(t *testing.T) {
	b := NewBlock(newCommitted(7, state{}))
	d, err := b.Prepare(8)
	require.NoError(t, err)
	require.Equal(t, flat.Delta{Height: 8}, d)
	_, err = b.Prepare(7)
	require.Error(t, err)
}

func TestReadErrors(t *testing.T) {
	r := newCommitted(7, state{"bank": {"a": "1"}})
	b := NewBlock(r)
	b.Set("bank", []byte("a"), []byte("2"))
	r.fail = flat.ErrCorrupt
	_, err := b.Prepare(8)
	require.ErrorIs(t, err, flat.ErrCorrupt)
	it, err := b.Iterator("bank", nil, nil, false)
	require.NoError(t, err)
	require.False(t, it.Valid(), "a failed scan must not continue with writes alone")
	require.ErrorIs(t, it.Error(), flat.ErrCorrupt)

	r.fail = nil
	d, err := b.Prepare(8)
	require.NoError(t, err, "a failed Prepare is not cached")
	require.Len(t, d.Stores[0].Changes, 1)
}

func TestIteratorIgnoresLaterWrites(t *testing.T) {
	b := NewBlock(newCommitted(1, state{"bank": {"b": "1", "d": "1"}}))
	b.Set("bank", []byte("a"), []byte("2"))
	b.Set("bank", []byte("c"), []byte("2"))
	it, err := b.Iterator("bank", nil, nil, false)
	b.Set("bank", []byte("c"), []byte("3"))
	b.Set("bank", []byte("cc"), []byte("3"))
	b.Delete("bank", []byte("d"))
	require.Equal(t, []record{{"a", "2"}, {"b", "1"}, {"c", "2"}, {"d", "1"}}, collect(t, it, err))
}

// TestModel runs random blocks through SDK cache branches, some of them
// reverted, and compares every view of the Block with plain maps.
func TestModel(t *testing.T) {
	stores := []string{"acc", "bank", "evm"}
	for seed := range int64(200) {
		rng := rand.New(rand.NewSource(seed))
		randKey := func() string {
			key := make([]byte, 1+rng.Intn(3))
			for i := range key {
				key[i] = []byte{0x00, 0x01, 'a', 0xFF}[rng.Intn(4)]
			}
			return string(key)
		}
		bound := func() []byte {
			if rng.Intn(3) == 0 {
				return nil
			}
			return []byte(randKey())
		}

		base := state{}
		for height := int64(1); height <= 10; height++ {
			r := newCommitted(height-1, base)
			b := NewBlock(r)
			live := base.clone()
			written := map[string]bool{}

			for range rng.Intn(12) { // transactions
				name := stores[rng.Intn(len(stores))]
				branch := kvStore{block: b, name: name}.CacheWrap().(types.CacheKVStore)
				after := live.clone()
				touched := map[string]bool{}
				for range rng.Intn(10) {
					key := randKey()
					touched[name+"/"+key] = true
					if rng.Intn(3) == 0 {
						branch.Delete([]byte(key))
						delete(after[name], key)
					} else {
						val := []string{"", "x", "y"}[rng.Intn(3)]
						branch.Set([]byte(key), []byte(val))
						after.set(name, key, val)
					}
				}
				if rng.Intn(4) > 0 {
					branch.Write()
					live = after
					maps.Copy(written, touched)
				}
				if rng.Intn(4) == 0 {
					got, err := b.Prepare(height)
					require.NoError(t, err)
					requireDelta(t, diff(height, base, live), got)
				}
			}

			got, err := b.Prepare(height)
			require.NoError(t, err)
			requireDelta(t, diff(height, base, live), got)
			require.Len(t, r.reads, len(written), "only written keys are read")
			for key, n := range r.reads {
				require.Equal(t, 1, n, "committed reads of %x", key)
			}

			for _, name := range stores {
				start, end, reverse := bound(), bound(), rng.Intn(2) == 0
				it, err := b.Iterator(name, start, end, reverse)
				require.Equal(t, records(live[name], start, end, reverse), collect(t, it, err),
					"seed %d height %d %s [%x, %x) reverse=%t", seed, height, name, start, end, reverse)
				key := randKey()
				v, err := b.Get(name, []byte(key))
				require.NoError(t, err)
				want, ok := live[name][key]
				require.Equal(t, ok, v.Present)
				require.Equal(t, want, string(v.Bytes))
			}
			base = live
		}
	}
}

func TestConcurrentReads(t *testing.T) {
	b := NewBlock(newCommitted(1, state{"bank": {"a": "1", "z": "1"}}))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				if _, err := b.Get("bank", []byte("k050")); err != nil {
					t.Error(err)
				}
				it, err := b.Iterator("bank", nil, nil, false)
				if err != nil {
					t.Error(err)
					return
				}
				for ; it.Valid(); it.Next() {
					_, _ = it.Key(), it.Value()
				}
				_ = it.Close()
			}
		})
	}
	for i := range 200 {
		b.Set("bank", fmt.Appendf(nil, "k%03d", i), []byte("v"))
		if _, err := b.Prepare(2); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}

func BenchmarkBlock(b *testing.B) {
	const keys = 5000
	base := state{"evm": {}}
	names := make([][]byte, keys)
	for i, n := range rand.New(rand.NewSource(1)).Perm(keys) {
		names[i] = fmt.Appendf(nil, "key-%032d", n)
		base.set("evm", string(names[i]), "old")
	}
	r := newCommitted(1, base)
	val := []byte("new value")
	b.ReportAllocs()
	for b.Loop() {
		block := NewBlock(r)
		for _, key := range names {
			block.Set("evm", key, val)
		}
		if _, err := block.Prepare(2); err != nil {
			b.Fatal(err)
		}
	}
}
