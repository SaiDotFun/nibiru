// Package multi is the CommitMultiStore of the flat store.
//
// Each height is one synced Pebble batch with the live records, the reverse
// deltas, the store summaries and the commit info, so the database always
// opens at exactly one height. Nothing selects this store by default.
package multi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachemulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/delta"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/listenkv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/mem"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/tracekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/transient"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/kv"
)

var (
	_ types.CommitMultiStore = (*Store)(nil)
	_ types.Queryable        = (*Store)(nil)
	_ types.HeightPruner     = (*Store)(nil)
)

// Store implements types.CommitMultiStore on flat records. One goroutine
// writes and commits. Other goroutines may read at the same time.
type Store struct {
	db      *pebble.DB
	logger  log.Logger
	readers readers

	mounts         map[types.StoreKey]types.StoreType
	keysByName     map[string]types.StoreKey
	initialVersion int64
	commitHeader   cmtproto.Header

	// block holds the writes since the loaded height, on a reader pinned there.
	block atomic.Pointer[delta.Block]
	// readFailure is the first failed read of the working state.
	readFailure atomic.Pointer[error]
	// summaries are those of the loaded height.
	summaries map[string]lthash.Summary
	// prepared is the result of the last prepare call.
	prepared *prepared
	// removed names stores that the next commit empties and drops.
	removed map[string]bool
	// tip is the last height on disk. It is above the loaded height only after
	// LoadVersion of an older height.
	tip int64

	mu             sync.RWMutex // guards the fields below
	stores         map[types.StoreKey]types.CommitKVStore
	snapshotHeader snapshotHeader
	latest         flat.Reader       // immutable reader shared with the working block at the tip
	lastCommitInfo *types.CommitInfo // nil until loaded
	source         types.CommitID    // IAVL's last commit, or zero

	interBlockCache types.MultiStorePersistentCache
	listeners       map[types.StoreKey][]types.WriteListener
	traceMu         sync.Mutex
	traceWriter     io.Writer
	traceContext    types.TraceContext

	pruneMu          sync.Mutex // guards the fields below
	pruningOptions   pruningtypes.PruningOptions
	snapshotInterval uint64
	pruner           *prune.Pruner // created on first use
}

// NewStore returns a Store on db that keeps all history. Mount the stores and
// load a version before using it. Call Close before closing db.
func NewStore(db *pebble.DB, logger log.Logger) *Store {
	return &Store{
		db:             db,
		logger:         logger,
		mounts:         map[types.StoreKey]types.StoreType{},
		keysByName:     map[string]types.StoreKey{},
		stores:         map[types.StoreKey]types.CommitKVStore{},
		listeners:      map[types.StoreKey][]types.WriteListener{},
		pruningOptions: pruningtypes.NewPruningOptions(pruningtypes.PruningNothing),
	}
}

// Close stops background pruning, a running Snapshot and Query, and releases
// every database snapshot. Later reads from the Store or its branches fail. It
// leaves the database open. Iterators of a branch must be closed before that.
func (s *Store) Close() error {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	s.resetPruner()
	return s.readers.closeAll()
}

// ---------------------------------------------------------------------------
// Mounting and access

func (s *Store) GetStoreType() types.StoreType { return types.StoreTypeMulti }

// MountStoreWithDB implements types.CommitMultiStore. Persistent stores share
// the multistore's database, because a height must be one batch.
func (s *Store) MountStoreWithDB(key types.StoreKey, typ types.StoreType, db dbm.DB) {
	if key == nil {
		panic("cannot mount a store with a nil key")
	}
	if db != nil {
		panic(fmt.Sprintf("store %s cannot have its own database", key.Name()))
	}
	if _, ok := s.keysByName[key.Name()]; ok {
		panic(fmt.Sprintf("duplicate store key name %v", key))
	}
	ok := false
	switch typ {
	case types.StoreTypeIAVL: // the SDK's name for a persistent store
		ok = true
	case types.StoreTypeTransient:
		_, ok = key.(*types.TransientStoreKey)
	case types.StoreTypeMemory:
		_, ok = key.(*types.MemoryStoreKey)
	}
	if !ok {
		panic(fmt.Sprintf("cannot mount %v as %v", key, typ))
	}
	s.mounts[key] = typ
	s.keysByName[key.Name()] = key
}

// GetCommitStore implements types.CommitMultiStore.
func (s *Store) GetCommitStore(key types.StoreKey) types.CommitStore {
	return s.GetCommitKVStore(key)
}

// GetCommitKVStore returns the store without its inter-block cache.
func (s *Store) GetCommitKVStore(key types.StoreKey) types.CommitKVStore {
	if s.interBlockCache != nil {
		if store := s.interBlockCache.Unwrap(key); store != nil {
			return store
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stores[key]
}

// GetStore implements types.MultiStore.
func (s *Store) GetStore(key types.StoreKey) types.Store {
	store := s.GetCommitKVStore(key)
	if store == nil {
		panic(fmt.Sprintf("store does not exist for key: %s", key.Name()))
	}
	return store
}

// GetKVStore implements types.MultiStore.
func (s *Store) GetKVStore(key types.StoreKey) types.KVStore {
	s.mu.RLock()
	mounted := s.stores[key]
	s.mu.RUnlock()
	if mounted == nil {
		panic(fmt.Sprintf("store does not exist for key: %s", key.Name()))
	}
	store := types.KVStore(mounted)
	if s.TracingEnabled() {
		store = tracekv.NewStore(store, s.traceWriter, s.tracingContext())
	}
	return s.listen(key, store)
}

func (s *Store) listen(key types.StoreKey, store types.KVStore) types.KVStore {
	if !s.ListeningEnabled(key) {
		return store
	}
	return listenkv.NewStore(store, key, s.listeners[key])
}

// CacheWrap implements types.CacheWrapper.
func (s *Store) CacheWrap() types.CacheWrap { return s.CacheMultiStore().(types.CacheWrap) }

// CacheWrapWithTrace implements types.CacheWrapper.
func (s *Store) CacheWrapWithTrace(io.Writer, types.TraceContext) types.CacheWrap {
	return s.CacheWrap()
}

// failRead panics, as a store does on a failed read, and records the failure for
// TakeReadFailure, because callers can recover the panic.
func (s *Store) failRead(err error) {
	s.readFailure.CompareAndSwap(nil, &err)
	panic(err)
}

// TakeReadFailure returns the first failed read of the working state since the
// last call, or nil. Reads of past heights are not recorded.
func (s *Store) TakeReadFailure() error {
	if err := s.readFailure.Swap(nil); err != nil {
		return *err
	}
	return nil
}

// CacheMultiStore branches the working state.
func (s *Store) CacheMultiStore() types.CacheMultiStore {
	return s.branch(func(_ types.StoreKey, store types.KVStore) types.KVStore { return store })
}

// CacheMultiStoreWithVersion branches the state at the end of a committed
// height. Transient and memory stores have no history and stay current.
func (s *Store) CacheMultiStoreWithVersion(version int64) (types.CacheMultiStore, error) {
	// The working block already pins this version. Retain only its
	// immutable base so queries never see uncommitted writes.
	s.mu.RLock()
	reader := s.latest
	s.mu.RUnlock()
	if reader == nil || reader.Height() != version {
		pinned, err := s.readers.pin(s.db, version)
		if err != nil {
			return nil, err
		}
		reader = pinned
	} else if s.readers.isClosed() {
		return nil, errClosed
	}
	return s.branch(func(key types.StoreKey, store types.KVStore) types.KVStore {
		if store.GetStoreType() != types.StoreTypeIAVL {
			return store
		}
		return &view{name: key.Name(), reader: func() flat.Reader { return reader }}
	}), nil
}

func (s *Store) branch(at func(types.StoreKey, types.KVStore) types.KVStore) types.CacheMultiStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stores := make(map[types.StoreKey]types.CacheWrapper, len(s.stores))
	for key, store := range s.stores {
		stores[key] = s.listen(key, at(key, store))
	}
	// The first argument backs records outside any store, which nobody writes.
	return cachemulti.NewFromKVStore(
		mem.NewStore(), stores, s.keysByName, s.traceWriter, s.tracingContext())
}

// ---------------------------------------------------------------------------
// Commit

// prepared is the outcome of the block's writes, ready to be committed.
type prepared struct {
	delta     flat.Delta
	summaries map[string]lthash.Summary
	info      types.CommitInfo
}

func (p *prepared) storeHash(name string) []byte {
	sum := p.summaries[name]
	hash := sum.Checksum()
	return hash[:]
}

// prepare reduces the block to its net change and hashes it. It writes
// nothing, and repeated calls without a write in between reuse the result.
func (s *Store) prepare() *prepared {
	version := s.nextVersion()
	net, err := s.block.Load().Prepare(version)
	if err != nil {
		s.failRead(err)
	}
	if s.prepared != nil && sameDelta(s.prepared.delta, net) {
		return s.prepared
	}

	p := &prepared{delta: net, summaries: maps.Clone(s.summaries)}
	for _, changed := range net.Stores {
		sum := p.summaries[changed.Store]
		sum.Apply(changed)
		p.summaries[changed.Store] = sum
	}
	p.info = newCommitInfo(version, s.persistentNames(), p.summaries)
	s.prepared = p
	return p
}

// sameDelta reports whether b is the delta that a delta.Block already returned
// as a: the Block hands out the same slice until the next write.
func sameDelta(a, b flat.Delta) bool {
	return a.Height == b.Height && len(a.Stores) == len(b.Stores) &&
		(len(a.Stores) == 0 || &a.Stores[0] == &b.Stores[0])
}

// persistentNames lists the stores that the app hash covers, sorted.
func (s *Store) persistentNames() []string {
	var names []string
	for key, typ := range s.mounts {
		if typ == types.StoreTypeIAVL && !s.removed[key.Name()] {
			names = append(names, key.Name())
		}
	}
	slices.Sort(names)
	return names
}

func (s *Store) nextVersion() int64 {
	last := s.LatestVersion()
	if last == 0 && s.initialVersion > 1 {
		return s.initialVersion
	}
	return last + 1
}

// WorkingHash returns the hash that the next Commit returns.
func (s *Store) WorkingHash() []byte { return s.prepare().info.Hash() }

// Commit makes the block durable in one synced batch. Pebble ends the
// process if it cannot write the batch, and a restart then finds either height.
//
// After LoadVersion of an older height, it instead checks that the block gives
// the hash already on disk and moves to it without writing.
func (s *Store) Commit() types.CommitID {
	p := s.prepare()
	version := p.info.Version
	info := p.info
	info.Timestamp = s.commitHeader.Time

	if version > s.tip {
		if s.commitHeader.Height != version {
			s.logger.Debug("commit header and version mismatch",
				"header_height", s.commitHeader.Height, "version", version)
		}
		if err := s.write(p, &info); err != nil {
			panic(fmt.Errorf("commit height %d: %w", version, err))
		}
		s.tip = version
	} else {
		stored, err := s.GetCommitInfo(version)
		if err != nil {
			panic(fmt.Errorf("replay height %d: %w", version, err))
		}
		switch {
		case bytes.Equal(stored.Hash(), info.Hash()):
		case version < s.source.Version:
			panic(fmt.Errorf("replay height %d: blocks up to %d were committed on IAVL "+
				"and may have no flat hash to compare with", version, s.source.Version))
		default:
			panic(fmt.Errorf("replay height %d: hash %X differs from the committed %X",
				version, info.Hash(), stored.Hash()))
		}
		info = *stored
	}

	reader, err := s.readers.pin(s.db, version)
	if err != nil {
		panic(fmt.Errorf("read committed height %d: %w", version, err))
	}
	s.mu.Lock()
	for key, store := range s.stores {
		if s.mounts[key] != types.StoreTypeIAVL {
			store.Commit() // clears a transient store
		} else if s.removed[key.Name()] {
			delete(s.stores, key)
			delete(s.mounts, key)
			delete(s.keysByName, key.Name())
		}
	}
	s.block.Store(delta.NewBlock(reader))
	s.latest = nil
	if version == s.tip {
		s.latest = reader
	}
	s.summaries, s.prepared, s.removed = p.summaries, nil, nil
	s.lastCommitInfo = &info
	s.mu.Unlock()

	if version == s.tip {
		if err := s.withPruner(func(p *prune.Pruner) error { return p.Committed(version) }); err != nil {
			panic(fmt.Errorf("prune: %w", err))
		}
	}
	return s.commitID(&info)
}

func (s *Store) write(p *prepared, info *types.CommitInfo) error {
	batch := s.db.NewBatch()
	defer batch.Close()
	if err := history.Append(batch, p.delta); err != nil {
		return err
	}
	if err := putLive(batch, p.delta.Stores, p.summaries); err != nil {
		return err
	}
	// Retire the summaries in the same batch as the records. Empty
	// imported stores have a summary even when there is no delta.
	for name := range s.removed {
		if err := batch.Delete(flat.SummaryKey(name), nil); err != nil {
			return err
		}
		delete(p.summaries, name)
	}
	if err := putCommitInfo(batch, info); err != nil {
		return err
	}
	if s.tip == 0 { // a new chain has no state below its first height
		if err := batch.Set(flat.MetaKey("backfill/oldest"), encodeHeight(info.Version), nil); err != nil {
			return err
		}
	}
	if s.source.Version != 0 && info.Version == s.source.Version+1 {
		if err := batch.Set(ActiveKey(), encodeHeight(info.Version), nil); err != nil {
			return err
		}
	}
	return batch.Commit(pebble.Sync)
}

// putLive writes the new state of every change and the changed summaries.
func putLive(batch *pebble.Batch, stores []flat.StoreDelta, summaries map[string]lthash.Summary) error {
	for _, store := range stores {
		for _, change := range store.Changes {
			key := flat.LiveKey(store.Store, change.Key)
			var err error
			if change.New.Present {
				err = batch.Set(key, change.New.Bytes, nil)
			} else {
				err = batch.Delete(key, nil)
			}
			if err != nil {
				return err
			}
		}
		sum := summaries[store.Store]
		if err := batch.Set(flat.SummaryKey(store.Store), sum[:], nil); err != nil {
			return err
		}
	}
	return nil
}

// commitRecords makes info's height the latest one.
func commitRecords(info types.CommitInfo) ([]snapshot.Record, error) {
	value, err := info.Marshal()
	return []snapshot.Record{
		{Key: history.CommitInfoKey(info.Version), Value: value},
		{Key: history.LatestKey(), Value: encodeHeight(info.Version)},
	}, err
}

func putCommitInfo(batch *pebble.Batch, info *types.CommitInfo) error {
	records, err := commitRecords(*info)
	if err != nil {
		return err
	}
	for _, record := range records {
		if err := batch.Set(record.Key, record.Value, nil); err != nil {
			return err
		}
	}
	return nil
}

// commitID returns the ID that the next header carries. At the last height
// committed on IAVL that is IAVL's.
func (s *Store) commitID(info *types.CommitInfo) types.CommitID {
	if info.Version != 0 && info.Version == s.source.Version {
		return s.source
	}
	return info.CommitID()
}

// LastCommitID implements types.Committer. Before a load it has only the
// version, which the upgrade store loader compares with the upgrade height.
func (s *Store) LastCommitID() types.CommitID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.lastCommitInfo == nil {
		latest, err := getHeight(s.db, history.LatestKey())
		if err != nil {
			panic(err)
		}
		return types.CommitID{Version: latest}
	}
	return s.commitID(s.lastCommitInfo)
}

func (s *Store) storeCommitID(name string) types.CommitID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, info := range s.lastCommitInfo.GetStoreInfos() {
		if info.Name == name {
			return info.CommitId
		}
	}
	return types.CommitID{}
}

// LatestVersion implements types.MultiStore.
func (s *Store) LatestVersion() int64 { return s.LastCommitID().Version }

// GetCommitInfo returns the stored commit info of a height.
func (s *Store) GetCommitInfo(version int64) (*types.CommitInfo, error) {
	return getCommitInfo(s.db, version)
}

// StoreKeysByName returns the keys of all mounted stores.
func (s *Store) StoreKeysByName() map[string]types.StoreKey { return s.keysByName }

// CheckStoreLayout fails unless the mounted persistent stores are exactly those
// of the commit at height.
func (s *Store) CheckStoreLayout(height int64) error {
	info, err := s.GetCommitInfo(height)
	if err != nil {
		return err
	}
	extra := map[string]bool{}
	for _, name := range s.persistentNames() {
		extra[name] = true
	}
	for _, store := range info.StoreInfos {
		if !extra[store.Name] {
			return fmt.Errorf("store layout mismatch at height %d: missing persistent store %q",
				height, store.Name)
		}
		delete(extra, store.Name)
	}
	if len(extra) != 0 {
		return fmt.Errorf("store layout mismatch at height %d: %d extra persistent stores",
			height, len(extra))
	}
	return nil
}

// SetCommitHeader sets the header whose time the next Commit records.
func (s *Store) SetCommitHeader(header cmtproto.Header) { s.commitHeader = header }

// ---------------------------------------------------------------------------
// Queries

// Query serves /<store>/key and /<store>/subspace at a committed height, the
// latest if the request has none. The flat store has no proofs.
func (s *Store) Query(req abci.RequestQuery) abci.ResponseQuery {
	fail := func(cause error, format string, args ...any) abci.ResponseQuery {
		return sdkerrors.QueryResult(sdkerrors.Wrapf(cause, format, args...), false)
	}
	name, path, ok := strings.Cut(strings.TrimPrefix(req.Path, "/"), "/")
	switch {
	case !strings.HasPrefix(req.Path, "/") || !ok || path != "key" && path != "subspace":
		return fail(sdkerrors.ErrUnknownRequest, "unexpected query path: %s", req.Path)
	case !s.isPersistent(name):
		return fail(sdkerrors.ErrUnknownRequest, "no such store: %s", name)
	case len(req.Data) == 0:
		return fail(sdkerrors.ErrTxDecode, "query cannot be zero length")
	case req.Prove:
		return fail(sdkerrors.ErrInvalidRequest, "the flat store has no proofs")
	}

	height := req.Height
	if height == 0 {
		height = s.LatestVersion()
	}
	if err := s.readers.startScan(); err != nil {
		return fail(sdkerrors.ErrInvalidRequest, "%s", err)
	}
	defer s.readers.scans.Done()
	reader, err := s.readers.pin(s.db, height)
	if err != nil {
		return fail(sdkerrors.ErrInvalidRequest, "%s", err)
	}
	defer s.readers.release(reader.handle)
	store := &view{name: name, reader: func() flat.Reader { return reader }}
	res := abci.ResponseQuery{Height: height, Key: req.Data}
	if path == "key" {
		res.Value = store.Get(req.Data)
		return res
	}
	var pairs kv.Pairs
	it := types.KVStorePrefixIterator(store, req.Data)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		pairs.Pairs = append(pairs.Pairs, kv.Pair{Key: it.Key(), Value: it.Value()})
	}
	if res.Value, err = pairs.Marshal(); err != nil {
		return fail(sdkerrors.ErrLogic, "encode pairs: %s", err)
	}
	return res
}

func (s *Store) isPersistent(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key, ok := s.keysByName[name]
	return ok && s.mounts[key] == types.StoreTypeIAVL
}

// ---------------------------------------------------------------------------
// Tracing, listening and caching

// SetTracer implements types.MultiStore.
func (s *Store) SetTracer(w io.Writer) types.MultiStore {
	s.traceWriter = w
	return s
}

// SetTracingContext merges tc into the tracing context.
func (s *Store) SetTracingContext(tc types.TraceContext) types.MultiStore {
	s.traceMu.Lock()
	defer s.traceMu.Unlock()
	s.traceContext = s.traceContext.Merge(tc)
	return s
}

func (s *Store) tracingContext() types.TraceContext {
	s.traceMu.Lock()
	defer s.traceMu.Unlock()
	return maps.Clone(s.traceContext)
}

// TracingEnabled implements types.MultiStore.
func (s *Store) TracingEnabled() bool { return s.traceWriter != nil }

// AddListeners implements types.CommitMultiStore.
func (s *Store) AddListeners(key types.StoreKey, listeners []types.WriteListener) {
	s.listeners[key] = append(s.listeners[key], listeners...)
}

// ListeningEnabled implements types.CommitMultiStore.
func (s *Store) ListeningEnabled(key types.StoreKey) bool { return len(s.listeners[key]) > 0 }

// SetInterBlockCache implements types.CommitMultiStore. It applies to stores
// loaded afterwards.
func (s *Store) SetInterBlockCache(c types.MultiStorePersistentCache) { s.interBlockCache = c }

// The IAVL settings have no meaning here.
func (s *Store) SetIAVLCacheSize(int)        {}
func (s *Store) SetIAVLDisableFastNode(bool) {}
func (s *Store) SetLazyLoading(bool)         {}

// SetInitialVersion sets the first height of a new chain.
func (s *Store) SetInitialVersion(version int64) error {
	s.initialVersion = version
	return nil
}

// ---------------------------------------------------------------------------
// Pruning and snapshots

// SetPruning implements types.Committer.
func (s *Store) SetPruning(opts pruningtypes.PruningOptions) {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	s.resetPruner()
	s.pruningOptions = opts
}

// GetPruning implements types.Committer.
func (s *Store) GetPruning() pruningtypes.PruningOptions {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	return s.pruningOptions
}

// SetSnapshotInterval implements snapshottypes.Snapshotter.
func (s *Store) SetSnapshotInterval(interval uint64) {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	s.resetPruner()
	s.snapshotInterval = interval
}

// PruneSnapshotHeight releases a height whose snapshot is finished.
func (s *Store) PruneSnapshotHeight(height int64) {
	err := s.withPruner(func(p *prune.Pruner) error {
		p.SnapshotDone(height)
		return nil
	})
	if err != nil {
		s.logger.Error("release snapshot height", "height", height, "err", err)
	}
}

// PruneStores implements types.HeightPruner for the prune command. The flat
// store keeps one unbroken range, so it prunes everything up to the highest
// given height, but never the latest one.
func (s *Store) PruneStores(_ bool, heights []int64) error {
	if len(heights) == 0 {
		return nil
	}
	tip, err := getHeight(s.db, history.LatestKey())
	if err != nil {
		return err
	}
	keep := max(tip-slices.Max(heights)-1, 0)

	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	s.resetPruner()
	pruner, err := prune.New(s.db, pruningtypes.NewCustomPruningOptions(uint64(keep), 1), 0)
	if err != nil {
		return err
	}
	defer pruner.Close()
	_, err = pruner.Prune(context.Background(), tip)
	return err
}

func (s *Store) resetPruner() {
	if s.pruner != nil {
		s.pruner.Close()
		s.pruner = nil
	}
}

func (s *Store) withPruner(f func(*prune.Pruner) error) error {
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	if s.readers.isClosed() { // the database may be closed too
		return errClosed
	}
	if s.pruner == nil {
		pruner, err := prune.New(s.db, s.pruningOptions, s.snapshotInterval)
		if err != nil {
			return err
		}
		pruner.SetLogger(s.logger)
		s.pruner = pruner
	}
	return f(s.pruner)
}

func newMemoryStore(typ types.StoreType) types.CommitKVStore {
	if typ == types.StoreTypeTransient {
		return transient.NewStore()
	}
	return mem.NewStore()
}

// RetainReplayBlocks holds all blocks while comparison is pending.
func (s *Store) RetainReplayBlocks() bool {
	pending, err := prune.PendingComparison(s.db)
	return err != nil || pending != 0
}
