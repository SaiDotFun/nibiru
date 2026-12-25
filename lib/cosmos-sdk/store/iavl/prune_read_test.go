package iavl

import (
	"errors"
	"fmt"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cosmos/iavl"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func historicalStore(t *testing.T) (*Store, *Store) {
	t.Helper()
	tree, err := iavl.NewMutableTree(dbm.NewMemDB(), 0, false)
	require.NoError(t, err)
	for _, value := range []string{"old", "new"} {
		for i := range 64 {
			_, err := tree.Set(fmt.Appendf(nil, "k%02d", i), []byte(value))
			require.NoError(t, err)
		}
		_, _, err := tree.SaveVersion()
		require.NoError(t, err)
	}
	store := UnsafeNewStore(tree)
	query, err := store.GetImmutable(1)
	require.NoError(t, err)
	return store, query
}

func TestReadDuringPruning(t *testing.T) {
	for _, pruneAt := range []int{-1, 0, 8} {
		for _, ascending := range []bool{true, false} {
			for _, cached := range []bool{false, true} {
				name := fmt.Sprintf("pruneAt=%d/ascending=%v/cached=%v", pruneAt, ascending, cached)
				t.Run(name, func(t *testing.T) {
					store, query := historicalStore(t)
					var view types.KVStore = query
					if cached {
						view = cachekv.NewStore(query)
					}
					if pruneAt == 0 {
						require.NoError(t, store.DeleteVersions(1))
					}
					open := view.Iterator
					if !ascending {
						open = view.ReverseIterator
					}
					seen := 0
					defer func() {
						if loss := recover(); loss != nil {
							require.NotEqual(t, -1, pruneAt)
							require.GreaterOrEqual(t, seen, pruneAt)
							require.Equal(t, fmt.Sprintf("IAVL version 1: read %d of 64 keys", seen), fmt.Sprint(loss))
							return
						}
						require.Equal(t, 64, seen)
					}()
					it := open(nil, nil)
					defer it.Close()
					for ; it.Valid(); it.Next() {
						require.Equal(t, "old", string(it.Value()))
						seen++
						if seen == pruneAt {
							require.NoError(t, store.DeleteVersions(1))
						}
					}
				})
			}
		}
	}
}

func TestHistoricalRanges(t *testing.T) {
	store, query := historicalStore(t)
	latest, err := store.GetImmutable(2)
	require.NoError(t, err)
	// MemDB walks the tree even at the latest version. Disk fast iterators
	// are covered separately by TestImmutableScanAcrossCommit.
	current := latest.Iterator(nil, nil)
	require.IsType(t, (*rangeIterator)(nil), current)
	require.NoError(t, current.Close())

	for _, tc := range []struct {
		start, end []byte
		count      int
	}{
		{nil, []byte("k03"), 3},
		{[]byte("k60"), nil, 4},
		{[]byte("k09"), []byte("k12"), 3},
		{[]byte("k09a"), []byte("k12a"), 3},
		{[]byte("k09a"), []byte("k10"), 0},
		{[]byte("k10"), []byte("k10"), 0},
	} {
		for _, open := range []func([]byte, []byte) types.Iterator{query.Iterator, query.ReverseIterator} {
			it := open(tc.start, tc.end)
			n := 0
			for ; it.Valid(); it.Next() {
				n++
			}
			require.NoError(t, it.Error())
			require.NoError(t, it.Close())
			require.Equal(t, tc.count, n)
		}
	}

	page := query.Iterator([]byte("k09"), []byte("k12"))
	require.True(t, page.Valid())
	page.Next()
	require.True(t, page.Valid())
	require.NoError(t, page.Close())
}

type readErrorDB struct {
	dbm.DB
	err error
}

func (db *readErrorDB) Get(key []byte) ([]byte, error) {
	if db.err != nil {
		return nil, db.err
	}
	return db.DB.Get(key)
}

func TestHistoricalRangeReadError(t *testing.T) {
	raw, err := dbm.NewDB("history", dbm.GoLevelDBBackend, t.TempDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, raw.Close()) }()
	db := &readErrorDB{DB: raw}
	// Walk the tree without a node cache so every child needs a database read.
	store, err := LoadStore(db, nil, types.NewKVStoreKey("history"), types.CommitID{}, false, 0, true)
	require.NoError(t, err)
	for i := range 64 {
		store.Set([]byte{byte(i)}, []byte("old"))
	}
	version := store.Commit().Version
	query, err := store.(*Store).GetImmutable(version)
	require.NoError(t, err)

	for _, open := range []func([]byte, []byte) types.Iterator{query.Iterator, query.ReverseIterator} {
		control := open(nil, nil)
		count := 0
		for ; control.Valid(); control.Next() {
			count++
		}
		require.NoError(t, control.Close())
		require.Equal(t, 64, count)

		db.err = errors.New("unreadable child")
		require.PanicsWithError(t, "IAVL version 1: read 0 of 64 keys", func() {
			it := open(nil, nil)
			defer it.Close()
		})
		// The bounds themselves must still be readable for an empty result.
		func() {
			defer func() { require.Contains(t, fmt.Sprint(recover()), "unreadable child") }()
			it := open([]byte{4}, []byte{9})
			defer it.Close()
		}()
		db.err = nil
	}
}
