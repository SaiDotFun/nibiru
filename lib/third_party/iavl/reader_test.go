package iavl

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
)

var errWrite = errors.New("write to a read-only database")

// readOnlyDB fails every write, so a test proves the Reader never writes.
type readOnlyDB struct{ dbm.DB }

func (readOnlyDB) Set([]byte, []byte) error     { return errWrite }
func (readOnlyDB) SetSync([]byte, []byte) error { return errWrite }
func (readOnlyDB) Delete([]byte) error          { return errWrite }
func (readOnlyDB) DeleteSync([]byte) error      { return errWrite }
func (readOnlyDB) NewBatch() dbm.Batch          { return readOnlyBatch{} }

type readOnlyBatch struct{}

func (readOnlyBatch) Set([]byte, []byte) error { return errWrite }
func (readOnlyBatch) Delete([]byte) error      { return errWrite }
func (readOnlyBatch) Write() error             { return errWrite }
func (readOnlyBatch) WriteSync() error         { return errWrite }
func (readOnlyBatch) Close() error             { return nil }

type record struct{ k, v string }

// scan lists records with an independent tree walk: the upstream Iterator.
func scan(t *testing.T, tree *ImmutableTree, start []byte) []record {
	var out []record
	_, err := tree.Iterate(func(k, v []byte) bool {
		if bytes.Compare(k, start) >= 0 {
			out = append(out, record{string(k), string(v)})
		}
		return false
	})
	require.NoError(t, err)
	return out
}

func records(t *testing.T, tree *ImmutableTree, start []byte) []record {
	var out []record
	require.NoError(t, tree.Records(start, func(k, v []byte) error {
		out = append(out, record{string(k), string(v)})
		return nil
	}))
	return out
}

// reference merges two full scans into the changes Changes must report.
func reference(t *testing.T, old, newer *ImmutableTree) []Change {
	a, b := scan(t, old, nil), scan(t, newer, nil)
	var out []Change
	for len(a) > 0 || len(b) > 0 {
		switch {
		case len(b) == 0 || len(a) > 0 && a[0].k < b[0].k:
			out = append(out, Change{[]byte(a[0].k), []byte(a[0].v), true})
			a = a[1:]
		case len(a) == 0 || b[0].k < a[0].k:
			out = append(out, Change{Key: []byte(b[0].k)})
			b = b[1:]
		default:
			if a[0].v != b[0].v {
				out = append(out, Change{[]byte(a[0].k), []byte(a[0].v), true})
			}
			a, b = a[1:], b[1:]
		}
	}
	return out
}

func changes(t *testing.T, old, newer *ImmutableTree) []Change {
	var out []Change
	require.NoError(t, Changes(old, newer, func(c Change) error {
		out = append(out, Change{bytes.Clone(c.Key), bytes.Clone(c.Value), c.Existed})
		return nil
	}))
	return out
}

// buildHistory saves versions with rotations, empty versions, unchanged
// versions and removals of everything, then prunes the first few.
func buildHistory(t *testing.T, db dbm.DB, seed int64) []int64 {
	tree, err := NewMutableTree(db, 64, false)
	require.NoError(t, err)
	rng := rand.New(rand.NewSource(seed))
	var versions []int64
	for v := 1; v <= 60; v++ {
		for j := 0; j < 40; j++ {
			k := []byte(fmt.Sprintf("%04d", rng.Intn(300)))
			switch {
			case v == 1 || v == 4: // Empty first version, then an unchanged one.
			case v == 2 || v == 3: // Fill single bytes, then remove them all.
				k = []byte{byte(j)}
				if v == 2 {
					_, err = tree.Set(k, []byte{})
				} else {
					_, _, err = tree.Remove(k)
				}
			case rng.Intn(3) == 0:
				_, _, err = tree.Remove(k)
			default:
				_, err = tree.Set(k, []byte{byte(rng.Intn(4))})
			}
			require.NoError(t, err)
		}
		_, version, err := tree.SaveVersion()
		require.NoError(t, err)
		versions = append(versions, version)
	}
	require.NoError(t, tree.DeleteVersions(5, 6, 7))
	return append(versions[:4], versions[7:]...)
}

func TestReaderRecordsAndChanges(t *testing.T) {
	for seed := int64(1); seed <= 4; seed++ {
		db := dbm.NewMemDB()
		versions := buildHistory(t, db, seed)
		r := NewReader(readOnlyDB{db}, 128)
		latest, err := r.Latest()
		require.NoError(t, err)
		require.Equal(t, versions[len(versions)-1], latest)
		_, err = r.Tree(6)
		require.ErrorIs(t, err, ErrVersionDoesNotExist)

		rng := rand.New(rand.NewSource(seed))
		var prev *ImmutableTree
		for _, v := range versions {
			tree, err := r.Tree(v)
			require.NoError(t, err)
			fast, err := tree.useFastIndex()
			require.NoError(t, err)
			require.Equal(t, v == latest, fast)

			all := scan(t, tree, nil)
			require.Equal(t, all, records(t, tree, nil))
			// Resume from a present key and from a key between records.
			for _, start := range [][]byte{
				[]byte(fmt.Sprintf("%04d", rng.Intn(300))),
				[]byte(fmt.Sprintf("%04d5", rng.Intn(300))),
				{0xff},
			} {
				require.Equal(t, scan(t, tree, start), records(t, tree, start))
			}
			if prev != nil {
				require.Equal(t, reference(t, prev, tree), changes(t, prev, tree))
				require.Equal(t, reference(t, tree, prev), changes(t, tree, prev))
			}
			prev = tree
		}
		// A diff across many versions at once.
		first, err := r.Tree(versions[0])
		require.NoError(t, err)
		require.Equal(t, reference(t, first, prev), changes(t, first, prev))
	}
}

func TestChangesSkipsSharedSubtrees(t *testing.T) {
	db := dbm.NewMemDB()
	tree, err := NewMutableTree(db, 0, false)
	require.NoError(t, err)
	for i := 0; i < 4096; i++ {
		_, err = tree.Set([]byte(fmt.Sprintf("%05d", i)), []byte{1})
		require.NoError(t, err)
	}
	_, _, err = tree.SaveVersion()
	require.NoError(t, err)
	_, err = tree.Set([]byte("02000"), []byte{2})
	require.NoError(t, err)
	_, _, err = tree.SaveVersion()
	require.NoError(t, err)

	reads := 0
	r := NewReader(countingDB{db, &reads}, 0)
	old, err := r.Tree(1)
	require.NoError(t, err)
	newer, err := r.Tree(2)
	require.NoError(t, err)
	got := changes(t, old, newer)
	require.Equal(t, []Change{{[]byte("02000"), []byte{1}, true}}, got)
	// Two paths of about 13 nodes each, not 8192 leaves.
	require.Less(t, reads, 64)
}

// countingDB counts node reads to show Changes skips equal subtrees.
type countingDB struct {
	dbm.DB
	reads *int
}

func (c countingDB) Get(k []byte) ([]byte, error) {
	*c.reads++
	return c.DB.Get(k)
}

func TestRecordsStopsOnError(t *testing.T) {
	db := dbm.NewMemDB()
	buildHistory(t, db, 9)
	r := NewReader(db, 0)
	latest, err := r.Latest()
	require.NoError(t, err)
	stop := errors.New("stop")
	for _, v := range []int64{latest, latest - 1} {
		tree, err := r.Tree(v)
		require.NoError(t, err)
		n := 0
		err = tree.Records(nil, func(k, v []byte) error {
			n++
			if n == 3 {
				return stop
			}
			return nil
		})
		require.ErrorIs(t, err, stop)
		require.Equal(t, 3, n)
	}
}

// TestReaderUpstreamFixture reads the database written by upstream v0.20.0
// through a store that rejects writes.
func TestReaderUpstreamFixture(t *testing.T) {
	want := fixtureTrace(t)
	db, err := dbm.NewGoLevelDB(fixtureDBName, copyFixture(t))
	require.NoError(t, err)
	defer db.Close()
	r := NewReader(readOnlyDB{db}, 0)
	latest, err := r.Latest()
	require.NoError(t, err)
	require.Equal(t, want.Latest, latest)
	var prev *ImmutableTree
	for v, root := range want.Retained {
		tree, err := r.Tree(v)
		require.NoError(t, err)
		got, err := tree.Hash()
		require.NoError(t, err)
		require.Equal(t, root, hex.EncodeToString(got))
		require.Equal(t, scan(t, tree, nil), records(t, tree, nil))
		if prev != nil {
			require.Equal(t, reference(t, prev, tree), changes(t, prev, tree))
		}
		prev = tree
	}
}
