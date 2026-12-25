package cachekv_test

import (
	"fmt"
	"math/rand"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/dbadapter"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// One store with an undo log must behave like a stack of cache stores under
// random writes, reads, iterations, snapshots and reverts.
func TestUndoLogMatchesStackedStores(t *testing.T) {
	for seed := int64(0); seed < 200; seed++ {
		r := rand.New(rand.NewSource(seed))
		newParent := func() *recordingStore {
			return &recordingStore{Store: dbadapter.Store{DB: dbm.NewMemDB()}}
		}
		stackRoot, flatRoot := newParent(), newParent()
		key := func() []byte { return []byte(fmt.Sprintf("k%02d", r.Intn(40))) }
		for i := 0; i < 20; i++ {
			k, v := key(), []byte{byte(i)}
			stackRoot.Set(k, v)
			flatRoot.Set(k, v)
		}

		stack := []*cachekv.Store{cachekv.NewStore(stackRoot)}
		log := new(cachekv.UndoLog)
		flat := cachekv.NewStore(flatRoot)
		flat.SetUndoLog(log)
		var marks []int

		for step := 0; step < 400; step++ {
			top := stack[len(stack)-1]
			switch op := r.Intn(12); {
			case op < 4:
				k, v := key(), []byte(fmt.Sprint(step))
				top.Set(k, v)
				flat.Set(k, v)
			case op < 6:
				k := key()
				top.Delete(k)
				flat.Delete(k)
			case op < 8:
				k := key()
				require.Equal(t, top.Get(k), flat.Get(k), "seed %d step %d", seed, step)
			case op == 8:
				start, end, reverse := key(), key(), r.Intn(2) == 0
				if string(start) > string(end) {
					start, end = end, start
				}
				require.Equal(t, dump(top, start, end, reverse),
					dump(flat, start, end, reverse), "seed %d step %d", seed, step)
			case op < 11:
				stack = append(stack, cachekv.NewStore(top))
				marks = append(marks, log.Mark())
			case len(marks) > 0:
				n := r.Intn(len(marks))
				stack = stack[:n+1]
				log.RevertTo(marks[n])
				marks = marks[:n]
			}
		}
		for i := len(stack) - 1; i >= 0; i-- {
			stack[i].Write()
		}
		flat.Write()
		require.Equal(t, stackRoot.writes, flatRoot.writes, "seed %d", seed)
		require.Equal(t, dump(stackRoot, nil, nil, false), dump(flatRoot, nil, nil, false), "seed %d", seed)
	}
}

// Writing a key again needs no new entry until the next mark.
func TestUndoLogRecordsKeyOncePerMark(t *testing.T) {
	log := new(cachekv.UndoLog)
	store := cachekv.NewStore(dbadapter.Store{DB: dbm.NewMemDB()})
	store.SetUndoLog(log)
	key := []byte("key")

	start := log.Mark()
	for i := range 10 {
		store.Set(key, []byte{byte(i)})
	}
	middle := log.Mark()
	require.Equal(t, start+1, middle)
	store.Delete(key)
	store.Set(key, []byte("last"))
	require.Equal(t, middle+1, log.Mark())

	log.RevertTo(middle)
	require.Equal(t, []byte{9}, store.Get(key))
	store.Set(key, []byte("again")) // needs an entry of its own after the revert
	log.RevertTo(middle)
	require.Equal(t, []byte{9}, store.Get(key))
	log.RevertTo(start)
	require.Nil(t, store.Get(key))
}

// recordingStore records writes. Writing an unchanged value still counts,
// because it changes the hash of an IAVL store.
type recordingStore struct {
	dbadapter.Store
	writes []string
}

func (s *recordingStore) Set(key, value []byte) {
	s.writes = append(s.writes, fmt.Sprintf("set %s=%s", key, value))
	s.Store.Set(key, value)
}

func (s *recordingStore) Delete(key []byte) {
	s.writes = append(s.writes, fmt.Sprintf("delete %s", key))
	s.Store.Delete(key)
}

func dump(s types.KVStore, start, end []byte, reverse bool) (out []string) {
	open := s.Iterator
	if reverse {
		open = s.ReverseIterator
	}
	iter := open(start, end)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		out = append(out, fmt.Sprintf("%s=%s", iter.Key(), iter.Value()))
	}
	return out
}
