// Package memstore is a CommitMultiStore for benchmarks that keeps the latest
// state in ordered maps. It has no Merkle tree, no hash, no history and no
// disk, so an app on it shows what remains when the store costs almost nothing.
package memstore

import (
	"bytes"
	"io"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/tidwall/btree"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachemulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/mem"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/transient"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Row is one record.
type Row struct{ Key, Value []byte }

// Store implements the parts of types.CommitMultiStore that running blocks
// needs. The embedded nil interface makes every other method panic. It is not
// safe for concurrent use.
type Store struct {
	types.CommitMultiStore

	version int64
	time    time.Time
	keys    map[string]types.StoreKey
	stores  map[types.StoreKey]types.KVStore
	initial map[string][]Row
}

var _ types.CommitMultiStore = (*Store)(nil)

// New returns a store at version that holds the given rows by store name.
func New(version int64, rows map[string][]Row) *Store {
	return &Store{
		version: version, initial: rows,
		keys:   map[string]types.StoreKey{},
		stores: map[types.StoreKey]types.KVStore{},
	}
}

func (s *Store) GetStoreType() types.StoreType { return types.StoreTypeMulti }

func (s *Store) MountStoreWithDB(key types.StoreKey, typ types.StoreType, _ dbm.DB) {
	s.keys[key.Name()] = key
	switch typ {
	case types.StoreTypeTransient:
		s.stores[key] = transient.NewStore()
	case types.StoreTypeMemory:
		s.stores[key] = mem.NewStore()
	default:
		kv := newKV()
		for _, row := range s.initial[key.Name()] {
			kv.Set(row.Key, row.Value)
		}
		s.stores[key] = kv
	}
}

func (s *Store) LoadLatestVersion() error                               { return nil }
func (s *Store) LoadLatestVersionAndUpgrade(*types.StoreUpgrades) error { return nil }
func (s *Store) LatestVersion() int64                                   { return s.version }
func (s *Store) LastCommitID() types.CommitID                           { return types.CommitID{Version: s.version} }
func (s *Store) WorkingHash() []byte                                    { return nil }
func (s *Store) SetCommitHeader(header cmtproto.Header)                 { s.time = header.Time }
func (s *Store) TracingEnabled() bool                                   { return false }
func (s *Store) ListeningEnabled(types.StoreKey) bool                   { return false }
func (s *Store) SetInterBlockCache(types.MultiStorePersistentCache)     {}
func (s *Store) SetPruning(pruningtypes.PruningOptions)                 {}
func (s *Store) GetKVStore(key types.StoreKey) types.KVStore            { return s.stores[key] }
func (s *Store) GetStore(key types.StoreKey) types.Store                { return s.stores[key] }
func (s *Store) CacheWrap() types.CacheWrap                             { return s.CacheMultiStore().(types.CacheWrap) }
func (s *Store) CacheWrapWithTrace(io.Writer, types.TraceContext) types.CacheWrap {
	return s.CacheWrap()
}

// SetTracer implements types.MultiStore. The store does not trace.
func (s *Store) SetTracer(io.Writer) types.MultiStore { return s }

func (s *Store) GetPruning() pruningtypes.PruningOptions {
	return pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)
}

// GetCommitInfo implements types.CommitInfoStore for the latest version only.
func (s *Store) GetCommitInfo(version int64) (*types.CommitInfo, error) {
	return &types.CommitInfo{Version: version, Timestamp: s.time}, nil
}

func (s *Store) CacheMultiStore() types.CacheMultiStore {
	stores := make(map[types.StoreKey]types.CacheWrapper, len(s.stores))
	for key, store := range s.stores {
		stores[key] = store
	}
	return cachemulti.NewFromKVStore(mem.NewStore(), stores, s.keys, nil, nil)
}

// CacheMultiStoreWithVersion branches the latest state, whatever the version.
func (s *Store) CacheMultiStoreWithVersion(int64) (types.CacheMultiStore, error) {
	return s.CacheMultiStore(), nil
}

// Commit only counts: the block's writes are already in the maps.
func (s *Store) Commit() types.CommitID {
	s.version++
	for _, store := range s.stores {
		if t, ok := store.(*transient.Store); ok {
			t.Commit()
		}
	}
	return s.LastCommitID()
}

type kv struct{ rows *btree.BTreeG[Row] }

func newKV() *kv {
	return &kv{btree.NewBTreeGOptions(
		func(a, b Row) bool { return bytes.Compare(a.Key, b.Key) < 0 },
		btree.Options{NoLocks: true})}
}

func (s *kv) GetStoreType() types.StoreType { return types.StoreTypeIAVL }
func (s *kv) CacheWrap() types.CacheWrap    { return cachekv.NewStore(s) }
func (s *kv) CacheWrapWithTrace(io.Writer, types.TraceContext) types.CacheWrap {
	return s.CacheWrap()
}

func (s *kv) Get(key []byte) []byte {
	row, _ := s.rows.Get(Row{Key: key})
	return row.Value
}

func (s *kv) Has(key []byte) bool {
	_, ok := s.rows.Get(Row{Key: key})
	return ok
}

func (s *kv) Set(key, value []byte) {
	types.AssertValidKey(key)
	types.AssertValidValue(value)
	s.rows.Set(Row{key, value})
}

func (s *kv) Delete(key []byte) { s.rows.Delete(Row{Key: key}) }

func (s *kv) Iterator(start, end []byte) types.Iterator {
	it := &iterator{rows: s.rows.Iter(), start: start, end: end}
	if start == nil {
		it.valid = it.rows.First()
	} else {
		it.valid = it.rows.Seek(Row{Key: start})
	}
	return it.check()
}

func (s *kv) ReverseIterator(start, end []byte) types.Iterator {
	it := &iterator{rows: s.rows.Iter(), start: start, end: end, reverse: true}
	if end != nil && it.rows.Seek(Row{Key: end}) {
		it.valid = it.rows.Prev() // end is exclusive
	} else {
		it.valid = it.rows.Last()
	}
	return it.check()
}

type iterator struct {
	rows           btree.IterG[Row]
	start, end     []byte
	reverse, valid bool
}

func (it *iterator) check() *iterator {
	if it.valid {
		key := it.rows.Item().Key
		it.valid = (it.start == nil || bytes.Compare(key, it.start) >= 0) &&
			(it.end == nil || bytes.Compare(key, it.end) < 0)
	}
	return it
}

func (it *iterator) Next() {
	if !it.valid {
		panic("memstore: Next on an exhausted iterator")
	}
	if it.reverse {
		it.valid = it.rows.Prev()
	} else {
		it.valid = it.rows.Next()
	}
	it.check()
}

func (it *iterator) Domain() (start, end []byte) { return it.start, it.end }
func (it *iterator) Valid() bool                 { return it.valid }
func (it *iterator) Key() []byte                 { return it.rows.Item().Key }
func (it *iterator) Value() []byte               { return it.rows.Item().Value }
func (it *iterator) Error() error                { return nil }
func (it *iterator) Close() error                { it.rows.Release(); return nil }
