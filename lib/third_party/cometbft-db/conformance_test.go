package db

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// conformanceEngine opens one backend in dir. The same dir reopens the same
// data; reopens is false for in-memory backends.
type conformanceEngine struct {
	name    string
	open    func(t *testing.T, dir string) DB
	reopens bool
}

func openBackend(backend BackendType) func(*testing.T, string) DB {
	return func(t *testing.T, dir string) DB {
		db, err := NewDB("conformance", backend, dir)
		require.NoError(t, err)
		return db
	}
}

// openPrefixed wraps a backend in a PrefixDB and writes keys just outside the
// prefix on both sides, so leaks across the prefix boundary show up.
func openPrefixed(backend BackendType) func(*testing.T, string) DB {
	return func(t *testing.T, dir string) DB {
		db := openBackend(backend)(t, dir)
		for _, k := range []string{"p", "p\xff", "q", "q\x00"} {
			require.NoError(t, db.Set([]byte(k), []byte("outside")))
		}
		return NewPrefixDB(db, []byte("p\x01"))
	}
}

func conformanceEngines() []conformanceEngine {
	return []conformanceEngine{
		{"goleveldb", openBackend(GoLevelDBBackend), true},
		{"pebbledb", openBackend(PebbleDBBackend), true},
		{"memdb", openBackend(MemDBBackend), false},
		{"prefixdb/memdb", openPrefixed(MemDBBackend), false},
		{"prefixdb/goleveldb", openPrefixed(GoLevelDBBackend), true},
		{"prefixdb/pebbledb", openPrefixed(PebbleDBBackend), true},
	}
}

// conformanceKeys covers single bytes at both ends of the byte range, keys
// that prefix each other, and longer keys.
var conformanceKeys = func() [][]byte {
	keys := [][]byte{
		{0x00}, {0x00, 0x00}, {0x01}, {0x7f}, {0xfe}, {0xff}, {0xff, 0xff},
		{0xff, 0x00},
	}
	for _, s := range []string{"a", "aa", "ab", "b", "ba", "key", "key/1"} {
		keys = append(keys, []byte(s))
	}
	return keys
}()

// model is the expected content of a DB.
type model map[string][]byte

func (m model) sortedKeys() []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// conformanceOps runs n random operations against db and m: single writes and
// deletes, sync and not, and batches that are written, synced or dropped.
func conformanceOps(t *testing.T, rng *rand.Rand, db DB, m model, n int) {
	t.Helper()
	pick := func() []byte { return conformanceKeys[rng.Intn(len(conformanceKeys))] }
	value := func() []byte {
		// Empty values are valid and must read back as present.
		v := make([]byte, rng.Intn(4))
		rng.Read(v)
		return v
	}
	for i := 0; i < n; i++ {
		switch rng.Intn(6) {
		case 0:
			k, v := pick(), value()
			require.NoError(t, db.Set(k, v))
			m[string(k)] = v
		case 1:
			k, v := pick(), value()
			require.NoError(t, db.SetSync(k, v))
			m[string(k)] = v
		case 2:
			k := pick()
			require.NoError(t, db.Delete(k))
			delete(m, string(k))
		case 3:
			k := pick()
			require.NoError(t, db.DeleteSync(k))
			delete(m, string(k))
		default:
			conformanceBatch(t, rng, db, m, pick, value)
		}
	}
}

func conformanceBatch(
	t *testing.T, rng *rand.Rand, db DB, m model,
	pick func() []byte, value func() []byte,
) {
	t.Helper()
	batch := db.NewBatch()
	staged := model{}
	deleted := map[string]bool{}
	for j := rng.Intn(8); j >= 0; j-- {
		k := pick()
		if rng.Intn(3) == 0 {
			require.NoError(t, batch.Delete(k))
			delete(staged, string(k))
			deleted[string(k)] = true
			continue
		}
		v := value()
		require.NoError(t, batch.Set(k, v))
		staged[string(k)] = v
		delete(deleted, string(k))
	}

	switch rng.Intn(3) {
	case 0:
		require.NoError(t, batch.Write())
	case 1:
		require.NoError(t, batch.WriteSync())
	default:
		// Dropped: nothing staged may reach the DB.
		require.NoError(t, batch.Close())
		require.ErrorIs(t, batch.Write(), errBatchClosed)
		return
	}
	for k := range deleted {
		delete(m, k)
	}
	for k, v := range staged {
		m[k] = v
	}
	require.ErrorIs(t, batch.Set([]byte("a"), []byte{1}), errBatchClosed)
	require.ErrorIs(t, batch.Delete([]byte("a")), errBatchClosed)
	require.ErrorIs(t, batch.Write(), errBatchClosed)
	require.ErrorIs(t, batch.WriteSync(), errBatchClosed)
	require.NoError(t, batch.Close())
	require.NoError(t, batch.Close())
}

// conformanceDomains lists iterator bounds, including nil, equal, inverted
// and bounds that fall between stored keys.
func conformanceDomains() [][2][]byte {
	bounds := [][]byte{nil, {0x00}, {0x00, 0x00}, []byte("a"), []byte("ab"),
		[]byte("az"), []byte("key"), {0xff}, {0xff, 0xff, 0xff}}
	var domains [][2][]byte
	for _, start := range bounds {
		for _, end := range bounds {
			domains = append(domains, [2][]byte{start, end})
		}
	}
	return domains
}

func expectedRange(m model, start, end []byte, reverse bool) []string {
	var keys []string
	for _, k := range m.sortedKeys() {
		if IsKeyInDomain([]byte(k), start, end) {
			keys = append(keys, k)
		}
	}
	if reverse {
		for i, j := 0, len(keys)-1; i < j; i, j = i+1, j-1 {
			keys[i], keys[j] = keys[j], keys[i]
		}
	}
	return keys
}

func checkIterator(
	t *testing.T, m model, itr Iterator, start, end []byte, reverse bool,
) {
	t.Helper()
	gotStart, gotEnd := itr.Domain()
	require.Equal(t, start, gotStart)
	require.Equal(t, end, gotEnd)
	for _, k := range expectedRange(m, start, end, reverse) {
		require.True(t, itr.Valid(), "missing key %x", k)
		require.Equal(t, []byte(k), itr.Key())
		require.Equal(t, m[k], itr.Value(), "value of %x", k)
		itr.Next()
	}
	require.False(t, itr.Valid())
	require.Panics(t, func() { itr.Key() })
	require.Panics(t, func() { itr.Value() })
	require.Panics(t, func() { itr.Next() })
	require.NoError(t, itr.Error())
	require.NoError(t, itr.Close())
}

// checkModel compares every read path of db with m.
func checkModel(t *testing.T, db DB, m model) {
	t.Helper()
	for _, k := range conformanceKeys {
		want, ok := m[string(k)]
		got, err := db.Get(k)
		require.NoError(t, err)
		has, err := db.Has(k)
		require.NoError(t, err)
		require.Equal(t, ok, has, "Has(%x)", k)
		if !ok {
			require.Nil(t, got, "Get(%x)", k)
			continue
		}
		require.NotNil(t, got, "Get(%x)", k)
		require.True(t, bytes.Equal(want, got), "Get(%x)", k)
	}

	for _, d := range conformanceDomains() {
		start, end := d[0], d[1]
		if start != nil && end != nil && bytes.Compare(start, end) > 0 {
			// A start after end is an empty domain on every backend.
			for _, open := range []func([]byte, []byte) (Iterator, error){
				db.Iterator, db.ReverseIterator,
			} {
				itr, err := open(start, end)
				require.NoError(t, err)
				require.False(t, itr.Valid())
				require.NoError(t, itr.Close())
			}
			continue
		}
		itr, err := db.Iterator(start, end)
		require.NoError(t, err)
		checkIterator(t, m, itr, start, end, false)
		itr, err = db.ReverseIterator(start, end)
		require.NoError(t, err)
		checkIterator(t, m, itr, start, end, true)
	}
}

func checkInputErrors(t *testing.T, db DB) {
	t.Helper()
	for _, key := range [][]byte{nil, {}} {
		_, err := db.Get(key)
		require.ErrorIs(t, err, errKeyEmpty)
		_, err = db.Has(key)
		require.ErrorIs(t, err, errKeyEmpty)
		require.ErrorIs(t, db.Set(key, []byte{1}), errKeyEmpty)
		require.ErrorIs(t, db.SetSync(key, []byte{1}), errKeyEmpty)
		require.ErrorIs(t, db.Delete(key), errKeyEmpty)
		require.ErrorIs(t, db.DeleteSync(key), errKeyEmpty)
	}
	// A nil bound means unbounded; an empty one is an error.
	_, err := db.Iterator([]byte{}, nil)
	require.ErrorIs(t, err, errKeyEmpty)
	_, err = db.ReverseIterator(nil, []byte{})
	require.ErrorIs(t, err, errKeyEmpty)
	require.ErrorIs(t, db.Set([]byte("a"), nil), errValueNil)
	require.ErrorIs(t, db.SetSync([]byte("a"), nil), errValueNil)

	batch := db.NewBatch()
	require.ErrorIs(t, batch.Set(nil, []byte{1}), errKeyEmpty)
	require.ErrorIs(t, batch.Set([]byte("a"), nil), errValueNil)
	require.ErrorIs(t, batch.Delete([]byte{}), errKeyEmpty)
	require.NoError(t, batch.Close())
}

// TestConformance runs the same seeded operations, iterators, batches and
// reopens on every backend and compares each against one expected model.
func TestConformance(t *testing.T) {
	for _, e := range conformanceEngines() {
		t.Run(e.name, func(t *testing.T) {
			dir := t.TempDir()
			db := e.open(t, dir)
			checkInputErrors(t, db)

			rng := rand.New(rand.NewSource(1))
			m := model{}
			checkModel(t, db, m)
			for round := 0; round < 6; round++ {
				conformanceOps(t, rng, db, m, 200)
				checkModel(t, db, m)
				if e.reopens {
					require.NoError(t, db.Close())
					db = e.open(t, dir)
					checkModel(t, db, m)
				}
			}
			require.NoError(t, db.Close())
		})
	}
}

// TestConformance_SameResultOnEveryBackend checks that every backend ends in
// the same state after the same operations, independent of the model.
func TestConformance_SameResultOnEveryBackend(t *testing.T) {
	var want []string
	for _, e := range conformanceEngines() {
		db := e.open(t, t.TempDir())
		conformanceOps(t, rand.New(rand.NewSource(7)), db, model{}, 500)
		var got []string
		itr, err := db.Iterator(nil, nil)
		require.NoError(t, err)
		for ; itr.Valid(); itr.Next() {
			got = append(got, fmt.Sprintf("%x=%x", itr.Key(), itr.Value()))
		}
		require.NoError(t, itr.Close())
		require.NoError(t, db.Close())
		if want == nil {
			want = got
			continue
		}
		require.Equal(t, want, got, e.name)
	}
	require.NotEmpty(t, want)
}

func TestCopy_GoLevelDBToPebble(t *testing.T) {
	dir := t.TempDir()
	src, err := NewGoLevelDB("old", dir)
	require.NoError(t, err)
	m := model{}
	conformanceOps(t, rand.New(rand.NewSource(3)), src, m, 500)
	// Enough data to cross the batch size more than once.
	big := bytes.Repeat([]byte{0xab}, 1<<20)
	for i := 0; i < 40; i++ {
		k := fmt.Sprintf("big/%02d", i)
		require.NoError(t, src.Set([]byte(k), big))
		m[k] = big
	}

	dst, err := NewPebbleDB("new", dir)
	require.NoError(t, err)
	require.NoError(t, Copy(dst, src))
	require.NoError(t, src.Close())
	require.NoError(t, dst.Close())

	reopened, err := NewDB("new", PebbleDBBackend, dir)
	require.NoError(t, err)
	defer reopened.Close()
	checkModel(t, reopened, m)
	itr, err := reopened.Iterator(nil, nil)
	require.NoError(t, err)
	n := 0
	for ; itr.Valid(); itr.Next() {
		n++
	}
	require.NoError(t, itr.Close())
	require.Equal(t, len(m), n)
}
