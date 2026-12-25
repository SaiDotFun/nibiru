package router

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachemulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/iavl"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/mem"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

// Store is a flat store that answers heights below its own history from the
// IAVL store that the node ran on before the switch. Only the three historical
// reads of BaseApp are routed; blocks run on the flat store alone.
type Store struct {
	*multi.Store
	router Router[reads]

	frozenDB dbm.DB
	last     int64 // the height at which frozenDB ends
	logger   log.Logger

	mu     sync.Mutex
	loaded *rootmulti.Store // nil until an old height is first read
}

// reads is what a request asks of a store at a height.
type reads interface {
	CacheMultiStoreWithVersion(int64) (types.CacheMultiStore, error)
	GetCommitInfo(int64) (*types.CommitInfo, error)
	Query(abci.RequestQuery) abci.ResponseQuery
}

var (
	_ types.CommitMultiStore = (*Store)(nil)
	_ types.Queryable        = (*Store)(nil)
)

// NewStore adds the heights in frozenDB to live, a store on db. frozenDB is the
// node's old application.db. Open it read-only: nothing here writes to it, and
// one more block there would fork the node from its own state. It must end at
// the commit that the flat store took over from.
func NewStore(live *multi.Store, db *pebble.DB, frozenDB dbm.DB, logger log.Logger) (*Store, error) {
	last := rootmulti.GetLatestVersion(frozenDB)
	info, err := rootmulti.NewStore(frozenDB, logger).GetCommitInfo(last)
	if err != nil {
		return nil, fmt.Errorf("router: frozen store: %w", err)
	}
	source, err := readSource(db)
	if err != nil {
		return nil, err
	}
	if source.Version != last || !bytes.Equal(source.Hash, info.Hash()) {
		return nil, fmt.Errorf("router: the frozen store ends at %d with app hash %X, the flat store took over at %d from %X",
			last, info.Hash(), source.Version, source.Hash)
	}

	s := &Store{Store: live, frozenDB: frozenDB, last: last, logger: logger}
	s.router = Router[reads]{
		Flat: Source[reads]{
			Coverage: func() (Coverage, error) {
				snap := db.NewSnapshot()
				defer snap.Close()
				covered, err := history.ReadCoverage(snap)
				return Coverage{First: covered.Oldest, Last: covered.Tip}, err
			},
			At: func(int64) (reads, error) { return live, nil },
		},
		Frozen: Source[reads]{
			// A height that IAVL pruned fails when it is read.
			Coverage: func() (Coverage, error) { return Coverage{First: 1, Last: last}, nil },
			At: func(h int64) (reads, error) {
				// A frozen database keeps data even after the flat pruner expires it.
				cutoff, err := prune.Cutoff(db)
				if err != nil {
					return nil, err
				}
				if h < cutoff {
					return nil, fmt.Errorf("%w: %d", flat.ErrPruned, h)
				}
				return s.frozen()
			},
		},
	}
	return s, nil
}

func readSource(db pebble.Reader) (types.CommitID, error) {
	value, closer, err := db.Get(multi.SourceKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return types.CommitID{}, errors.New("router: the flat store did not take over from an IAVL store")
	}
	if err != nil {
		return types.CommitID{}, err
	}
	defer closer.Close()
	var info types.CommitInfo
	if err := info.Unmarshal(value); err != nil {
		return types.CommitID{}, fmt.Errorf("router: import source: %w", err)
	}
	return info.CommitID(), nil
}

// frozen loads the IAVL store at the first request, because the app mounts its
// stores after NewStore. After an error the next request tries again.
func (s *Store) frozen() (reads, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded == nil {
		store, err := s.loadFrozen()
		if err != nil {
			return nil, err
		}
		s.loaded = store
	}
	return frozen{s.loaded, s.Store}, nil
}

// loadFrozen mounts the stores that the app has now and IAVL had at its end.
func (s *Store) loadFrozen() (*rootmulti.Store, error) {
	store := rootmulti.NewStore(s.frozenDB, s.logger)
	store.SetIAVLDisableFastNode(true) // building the fast index would write
	store.SetLazyLoading(true)
	info, err := store.GetCommitInfo(s.last)
	if err != nil {
		return nil, err
	}
	for name, key := range s.StoreKeysByName() {
		if s.GetCommitKVStore(key).GetStoreType() != types.StoreTypeIAVL {
			continue
		}
		for _, had := range info.StoreInfos {
			if had.Name == name {
				store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
			}
		}
	}
	if err := store.LoadLatestVersion(); err != nil {
		return nil, fmt.Errorf("router: load the frozen store: %w", err)
	}
	return store, nil
}

// frozen reads persistent stores from IAVL and all others from the running app,
// as an IAVL node does for an old height.
type frozen struct {
	*rootmulti.Store
	live *multi.Store
}

// existed reports whether the height's commit has the named store. A store that
// an upgrade added later is empty at that height.
func (f frozen) existed(height int64) (func(name string) bool, error) {
	info, err := f.GetCommitInfo(height)
	if err != nil {
		return nil, err
	}
	return func(name string) bool {
		return slices.ContainsFunc(info.StoreInfos, func(s types.StoreInfo) bool { return s.Name == name })
	}, nil
}

func (f frozen) CacheMultiStoreWithVersion(height int64) (types.CacheMultiStore, error) {
	existed, err := f.existed(height)
	if err != nil {
		return nil, err
	}
	old, err := f.Store.CacheMultiStoreWithVersion(height)
	if err != nil {
		return nil, err
	}
	now := f.live.CacheMultiStore()
	keys, had := f.live.StoreKeysByName(), f.StoreKeysByName()
	stores := make(map[types.StoreKey]types.CacheWrapper, len(keys))
	for name, key := range keys {
		switch {
		case f.live.GetCommitKVStore(key).GetStoreType() != types.StoreTypeIAVL:
			stores[key] = now.GetKVStore(key)
		case !existed(name):
			stores[key] = mem.NewStore()
		case had[name] == nil:
			return nil, fmt.Errorf("router: store %q was removed and added again after height %d", name, height)
		default:
			stores[key] = old.GetKVStore(key)
		}
	}
	return cachemulti.NewFromKVStore(mem.NewStore(), stores, keys, nil, nil), nil
}

// Query fails for a height that IAVL pruned. The IAVL store itself answers as if
// the key did not exist.
func (f frozen) Query(req abci.RequestQuery) abci.ResponseQuery {
	name, _, _ := strings.Cut(strings.TrimPrefix(req.Path, "/"), "/")
	if key := f.StoreKeysByName()[name]; key != nil {
		existed, err := f.existed(req.Height)
		if err != nil {
			return invalid(err)
		}
		store := f.GetCommitKVStore(key).(*iavl.Store)
		if existed(name) && !store.VersionExists(req.Height) {
			return invalid(fmt.Errorf("%w: %d", flat.ErrPruned, req.Height))
		}
	}
	return f.Store.Query(req)
}

func invalid(err error) abci.ResponseQuery {
	return sdkerrors.QueryResult(sdkerrors.Wrap(sdkerrors.ErrInvalidRequest, err.Error()), false)
}

// CacheMultiStoreWithVersion implements types.MultiStore.
func (s *Store) CacheMultiStoreWithVersion(height int64) (types.CacheMultiStore, error) {
	store, err := s.router.At(height)
	if err != nil {
		return nil, err
	}
	return store.CacheMultiStoreWithVersion(height)
}

// HistoricalView selects once, even if backfill publishes this height while
// the view opens. Commits at an already published height are immutable.
func (s *Store) HistoricalView(height int64) (types.CacheMultiStore, *types.CommitInfo, error) {
	store, err := s.router.At(height)
	if err != nil {
		return nil, nil, err
	}
	info, err := store.GetCommitInfo(height)
	if err != nil {
		return nil, nil, err
	}
	if info == nil || info.Version != height {
		return nil, nil, fmt.Errorf("router: missing commit at height %d", height)
	}
	view, err := store.CacheMultiStoreWithVersion(height)
	return view, info, err
}

// GetCommitInfo implements types.CommitInfoStore. BaseApp takes the block time
// of an old height from it.
func (s *Store) GetCommitInfo(height int64) (*types.CommitInfo, error) {
	store, err := s.router.At(height)
	if err != nil {
		return nil, err
	}
	return store.GetCommitInfo(height)
}

// Query implements types.Queryable. Heights through the end of the IAVL store
// have proofs, also those that the flat store covers.
func (s *Store) Query(req abci.RequestQuery) abci.ResponseQuery {
	if req.Height == 0 {
		return s.Store.Query(req)
	}
	at := s.router.At
	if req.Prove && strings.HasSuffix(req.Path, "/key") && 0 < req.Height && req.Height <= s.last {
		at = s.router.Frozen.At
	}
	store, err := at(req.Height)
	if err != nil {
		return invalid(err)
	}
	return store.Query(req)
}
