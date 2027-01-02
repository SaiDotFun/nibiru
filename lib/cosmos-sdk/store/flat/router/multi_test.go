package router

import (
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
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// view is what one request reads: the stores and the block time of a height.
type view struct {
	stores types.CacheMultiStore
	time   time.Time
}

type committer interface {
	types.CommitMultiStore
	SetCommitHeader(tmproto.Header)
	GetCommitInfo(int64) (*types.CommitInfo, error)
}

func viewAt(s committer) func(int64) (view, error) {
	return func(height int64) (view, error) {
		ms, err := s.CacheMultiStoreWithVersion(height)
		if err != nil {
			return view{}, err
		}
		info, err := s.GetCommitInfo(height)
		if err != nil {
			return view{}, err
		}
		return view{ms, info.Timestamp}, nil
	}
}

func scan(s types.MultiStore, reverse bool) (out []string) {
	for _, key := range []types.StoreKey{bank, wasm} {
		store := s.GetKVStore(key)
		it := store.Iterator(nil, nil)
		if reverse {
			it.Close()
			it = store.ReverseIterator(nil, nil)
		}
		for ; it.Valid(); it.Next() {
			out = append(out, fmt.Sprintf("%s/%X=%X", key.Name(), it.Key(), it.Value()))
		}
		it.Close()
	}
	return out
}

// TestRouterAcrossTheSwitch freezes an IAVL store at height 10 and lets the
// flat store run on to 20. A third IAVL store that never stopped says what
// every height must look like.
func TestRouterAcrossTheSwitch(t *testing.T) {
	const last, tip = 10, 20
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	defer db.Close()
	live := multi.NewStore(db, log.NewNopLogger())
	defer live.Close()
	frozen := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
	reference := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
	for _, s := range []committer{live, frozen, reference} {
		s.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
		s.MountStoreWithDB(wasm, types.StoreTypeIAVL, nil)
		require.NoError(t, s.LoadLatestVersion())
		for h := int64(1); h <= tip; h++ {
			if s == committer(frozen) && h > last {
				break
			}
			rng := rand.New(rand.NewSource(h))
			block := s.CacheMultiStore()
			for _, key := range []types.StoreKey{bank, wasm} {
				for range 15 {
					k := []byte{0, byte(rng.Intn(20))}
					switch rng.Intn(4) {
					case 0:
						block.GetKVStore(key).Delete(k)
					case 1:
						block.GetKVStore(key).Set(k, []byte{})
					default:
						block.GetKVStore(key).Set(k, []byte{byte(h), byte(rng.Int())})
					}
				}
			}
			s.SetCommitHeader(tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC()})
			block.Write()
			require.Equal(t, h, s.Commit().Version)
		}
	}

	first := int64(last + 1)
	served := map[int64]string{}
	source := func(name string, s committer, coverage func() (Coverage, error)) Source[view] {
		return Source[view]{Coverage: coverage, At: func(h int64) (view, error) {
			served[h] = name
			return viewAt(s)(h)
		}}
	}
	r := Router[view]{
		Flat:   source("flat", live, func() (Coverage, error) { return Coverage{first, live.LastCommitID().Version}, nil }),
		Frozen: source("frozen", frozen, func() (Coverage, error) { return Coverage{1, last}, nil }),
	}
	// The boundary starts at the switch and moves back as backfill publishes.
	for _, first = range []int64{last + 1, 6, 1} {
		for h := int64(1); h <= tip; h++ {
			got, err := r.At(h)
			require.NoError(t, err)
			want, err := viewAt(reference)(h)
			require.NoError(t, err)
			require.Equal(t, scan(want.stores, false), scan(got.stores, false), "height %d", h)
			require.Equal(t, scan(want.stores, true), scan(got.stores, true), "height %d in reverse", h)
			require.True(t, want.time.Equal(got.time), "block time at %d", h)
			require.Equal(t, h >= first, served[h] == "flat", "height %d with flat from %d", h, first)
		}
	}
	_, err = r.At(tip + 1)
	require.ErrorIs(t, err, flat.ErrFutureHeight)
	require.EqualValues(t, last, frozen.LastCommitID().Version, "the frozen store must not advance")
}

// Prune after coverage selects flat but before the selected store reads
// the commit. Each call expires a different height.
func TestPruneAfterSelection(t *testing.T) {
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	defer db.Close()
	live := multi.NewStore(db, log.NewNopLogger())
	defer live.Close()
	live.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
	require.NoError(t, live.LoadLatestVersion())
	for range 4 {
		live.Commit()
	}
	s := &Store{Store: live, db: db}
	s.router.Flat.Coverage = func() (Coverage, error) {
		c, err := history.ReadCoverage(db)
		return Coverage{c.Oldest, c.Tip}, err
	}
	s.router.Flat.At = func(h int64) (reads, error) {
		require.NoError(t, live.PruneStores(false, []int64{h}))
		if h == 3 {
			// Leave a corrupt record below the new cutoff.
			require.NoError(t, db.Set(history.CommitInfoKey(h), []byte{0xff}, nil))
		}
		return live, nil
	}
	_, _, err = s.HistoricalView(1)
	require.ErrorIs(t, err, flat.ErrPruned)
	_, err = s.GetCommitInfo(2)
	require.ErrorIs(t, err, flat.ErrPruned)
	_, err = s.GetCommitInfo(3)
	require.ErrorIs(t, err, flat.ErrCorrupt)
	require.NotErrorIs(t, err, flat.ErrPruned)

	// Missing commit metadata at the cutoff is still an error in retained history.
	require.NoError(t, db.Delete(history.CommitInfoKey(4), nil))
	_, err = s.GetCommitInfo(4)
	require.ErrorIs(t, err, multi.ErrCommitInfoNotFound)
	require.ErrorContains(t, err, "no commit info found")
}
