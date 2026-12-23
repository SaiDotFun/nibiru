package router

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachemulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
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
	logger   log.Logger
	load     func() (*rootmulti.Store, error) // once, at the first old height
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

	s := &Store{Store: live, frozenDB: frozenDB, logger: logger}
	s.load = sync.OnceValues(s.loadFrozen)
	s.router = Router[reads]{
		Flat: Source[reads]{
			Coverage: func() Coverage {
				covered, err := history.ReadCoverage(db)
				if err != nil {
					return Coverage{First: 1} // no height; At below reports the error
				}
				return Coverage{First: covered.Oldest, Last: covered.Tip}
			},
			At: func(int64) (reads, error) { return live, nil },
		},
		Frozen: Source[reads]{
			// A height that IAVL pruned fails when it is read.
			Coverage: func() Coverage { return Coverage{First: 1, Last: last} },
			At: func(int64) (reads, error) {
				store, err := s.load()
				if err != nil {
					return nil, err
				}
				return frozen{store, live}, nil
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

// loadFrozen mounts the stores that the app has now and IAVL had at its end. It
// waits for the first request because the app mounts its stores after NewStore.
func (s *Store) loadFrozen() (*rootmulti.Store, error) {
	store := rootmulti.NewStore(s.frozenDB, s.logger)
	store.SetIAVLDisableFastNode(true) // building the fast index would write
	store.SetLazyLoading(true)
	info, err := store.GetCommitInfo(rootmulti.GetLatestVersion(s.frozenDB))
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

func (f frozen) CacheMultiStoreWithVersion(height int64) (types.CacheMultiStore, error) {
	old, err := f.Store.CacheMultiStoreWithVersion(height)
	if err != nil {
		return nil, err
	}
	now := f.live.CacheMultiStore()
	keys, had := f.live.StoreKeysByName(), f.StoreKeysByName()
	stores := make(map[types.StoreKey]types.CacheWrapper, len(keys))
	for name, key := range keys {
		switch {
		case had[name] != nil:
			stores[key] = old.GetKVStore(key)
		case f.live.GetCommitKVStore(key).GetStoreType() == types.StoreTypeIAVL:
			stores[key] = mem.NewStore() // added after the switch
		default:
			stores[key] = now.GetKVStore(key)
		}
	}
	return cachemulti.NewFromKVStore(mem.NewStore(), stores, keys, nil, nil), nil
}

// CacheMultiStoreWithVersion implements types.MultiStore.
func (s *Store) CacheMultiStoreWithVersion(height int64) (types.CacheMultiStore, error) {
	store, err := s.router.At(height)
	if err != nil {
		return nil, err
	}
	return store.CacheMultiStoreWithVersion(height)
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

// Query implements types.Queryable. Old heights still have IAVL proofs.
func (s *Store) Query(req abci.RequestQuery) abci.ResponseQuery {
	if req.Height == 0 {
		return s.Store.Query(req)
	}
	store, err := s.router.At(req.Height)
	if err != nil {
		return sdkerrors.QueryResult(sdkerrors.Wrap(sdkerrors.ErrInvalidRequest, err.Error()), false)
	}
	return store.Query(req)
}
