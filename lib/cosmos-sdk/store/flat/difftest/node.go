package difftest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/kv"
)

// Backend is a CommitMultiStore implementation under test. New must not load a
// version, and LastCommitID must report the committed tip before loading, as
// the upgrade module relies on it.
type Backend struct {
	Name string
	New  func(db dbm.DB) types.CommitMultiStore
	// SkipAbsentStores leaves out historical reads of stores that did not
	// exist at that height.
	SkipAbsentStores bool
	// SeparateCommits means each store commits on its own before the commit
	// info, so a crash can leave stores one height ahead of the tip.
	SeparateCommits bool
}

// heightKey is written to the transient and memory stores in every block.
var heightKey = []byte("height")

// Node runs a Model's Script on one open database.
type Node struct {
	MS    types.CommitMultiStore
	Model *Model
	// Writes records what the store listeners saw, per store and in order.
	Writes map[string][]types.StoreKVPair

	backend   Backend
	keys      map[string]*types.KVStoreKey
	listeners map[string]*types.MemoryListener
	transient *types.TransientStoreKey
	memory    *types.MemoryStoreKey
	memHeight []byte // what the memory store should hold
}

// Open mounts and loads the stores that the next block needs and applies that
// block's store upgrade, if it has one.
func (b Backend) Open(db dbm.DB, model *Model) (*Node, error) {
	n := &Node{
		MS:        b.New(db),
		backend:   b,
		Model:     model,
		Writes:    map[string][]types.StoreKVPair{},
		keys:      map[string]*types.KVStoreKey{},
		listeners: map[string]*types.MemoryListener{},
		transient: types.NewTransientStoreKey("transient"),
		memory:    types.NewMemoryStoreKey("memory"),
	}
	next := n.Next()
	var state State
	var upgrades *types.StoreUpgrades
	if next > model.Tip() {
		state = model.At(model.Tip())
	} else {
		state = model.Before(next)
		upgrades = model.Block(next).Upgrades
	}
	for _, name := range state.StoreNames() {
		key := types.NewKVStoreKey(name)
		n.keys[name] = key
		n.listeners[name] = types.NewMemoryListener(key)
		n.MS.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
		n.MS.AddListeners(key, []types.WriteListener{n.listeners[name]})
	}
	n.MS.MountStoreWithDB(n.transient, types.StoreTypeTransient, nil)
	n.MS.MountStoreWithDB(n.memory, types.StoreTypeMemory, nil)

	var err error
	if upgrades != nil {
		err = n.MS.LoadLatestVersionAndUpgrade(upgrades)
	} else {
		err = n.MS.LoadLatestVersion()
	}
	if err == nil && n.MS.LastCommitID().Version == 0 && model.Script.InitialHeight > 1 {
		err = n.MS.SetInitialVersion(model.Script.InitialHeight)
	}
	return n, err
}

// Close stops the store's background work, if it has any. It does not close
// the database.
func (n *Node) Close() error { return closeStore(n.MS) }

func closeStore(ms types.CommitMultiStore) error {
	switch c := ms.(type) {
	case interface{ Close() error }:
		return c.Close()
	case interface{ Close() }:
		c.Close()
	}
	return nil
}

// Next is the height of the next block to run.
func (n *Node) Next() int64 {
	if last := n.MS.LastCommitID().Version; last > 0 {
		return last + 1
	}
	return n.Model.Script.InitialHeight
}

// RunBlock executes and commits the next block and returns its app hash. With
// a non-nil rng it also compares reads with the model at every stage.
func (n *Node) RunBlock(rng *rand.Rand) ([]byte, error) {
	height := n.Next()
	state := n.Model.Before(height)
	deliver := n.MS.CacheMultiStore()
	if err := n.touchVolatile(deliver, height); err != nil {
		return nil, err
	}
	for i, tx := range n.Model.Block(height).Txs {
		branch := deliver.CacheMultiStore()
		for _, op := range tx.Ops {
			store := branch.GetKVStore(n.keys[op.Store])
			if op.Delete {
				store.Delete(op.Key)
			} else {
				store.Set(op.Key, op.Value)
			}
		}
		if rng != nil {
			pending := state.clone()
			pending.apply(tx.Ops)
			if err := n.check(branch, pending, rng); err != nil {
				return nil, fmt.Errorf("height %d tx %d: %w", height, i, err)
			}
		}
		if tx.Revert {
			continue
		}
		branch.Write()
		state.apply(tx.Ops)
		// Flush to the root store partway, then hash. A delta prepared for
		// this hash must not survive the later writes.
		if i == 1 {
			deliver.Write()
			deliver = n.MS.CacheMultiStore()
			n.MS.WorkingHash()
		}
	}
	deliver.Write()
	working := append([]byte{}, n.MS.WorkingHash()...)
	if rng != nil {
		if err := n.check(n.MS, state, rng); err != nil {
			return nil, fmt.Errorf("height %d before commit: %w", height, err)
		}
		if height > n.Model.Script.InitialHeight {
			if err := n.CheckHeight(height-1, rng); err != nil {
				return nil, fmt.Errorf("with height %d uncommitted: %w", height, err)
			}
		}
		if again := n.MS.WorkingHash(); !bytes.Equal(again, working) {
			return nil, fmt.Errorf("height %d: WorkingHash changed from %x to %x", height, working, again)
		}
	}
	id := n.MS.Commit()
	if id.Version != height || !bytes.Equal(id.Hash, working) {
		return nil, fmt.Errorf("height %d: WorkingHash %x, but Commit returned %d %x",
			height, working, id.Version, id.Hash)
	}
	if last := n.MS.LastCommitID(); last.Version != height || !bytes.Equal(last.Hash, id.Hash) {
		return nil, fmt.Errorf("height %d: LastCommitID %v, want %v", height, last, id)
	}
	for name, l := range n.listeners {
		n.Writes[name] = append(n.Writes[name], l.PopStateCache()...)
	}
	if rng != nil {
		if err := n.CheckTip(rng); err != nil {
			return nil, err
		}
	}
	return id.Hash, nil
}

// touchVolatile checks that the transient store starts each block empty and
// that the memory store survives commits but not a restart.
func (n *Node) touchVolatile(ms types.MultiStore, height int64) error {
	transient, memory := ms.GetKVStore(n.transient), ms.GetKVStore(n.memory)
	if got := transient.Get(heightKey); got != nil {
		return fmt.Errorf("height %d: transient store kept %x", height, got)
	}
	if got := memory.Get(heightKey); !bytes.Equal(got, n.memHeight) {
		return fmt.Errorf("height %d: memory store has %x, want %x", height, got, n.memHeight)
	}
	n.memHeight = binary.BigEndian.AppendUint64(nil, uint64(height))
	transient.Set(heightKey, n.memHeight)
	memory.Set(heightKey, n.memHeight)
	return nil
}

// CheckTip compares live reads with the model at the committed tip.
func (n *Node) CheckTip(rng *rand.Rand) error {
	height := n.MS.LastCommitID().Version
	if err := n.check(n.MS, n.Model.At(height), rng); err != nil {
		return fmt.Errorf("live height %d: %w", height, err)
	}
	return nil
}

// CheckHeight compares a historical view with the model. A store that is
// mounted now but did not exist at that height must read as empty, unless the
// backend sets SkipAbsentStores.
func (n *Node) CheckHeight(height int64, rng *rand.Rand) error {
	view, err := n.MS.CacheMultiStoreWithVersion(height)
	if err == nil {
		err = n.check(view, n.Model.At(height), rng)
	}
	if err != nil {
		return fmt.Errorf("historical height %d: %w", height, err)
	}
	return nil
}

// CheckHistory compares every height in [from, tip], and requires an error one
// above the tip unless the backend commits its stores separately.
func (n *Node) CheckHistory(from int64, rng *rand.Rand) error {
	tip := n.MS.LastCommitID().Version
	for h := from; h <= tip; h++ {
		if err := n.CheckHeight(h, rng); err != nil {
			return err
		}
		if err := n.checkQuery(h, rng); err != nil {
			return fmt.Errorf("query height %d: %w", h, err)
		}
	}
	if n.backend.SeparateCommits {
		return nil
	}
	if _, err := n.MS.CacheMultiStoreWithVersion(tip + 1); err == nil {
		return fmt.Errorf("height %d is above the tip but opened", tip+1)
	}
	return nil
}

// checkQuery compares ABCI store queries with the model. IAVL answers subspace
// queries from its live tree, so they are compared at the tip only.
func (n *Node) checkQuery(height int64, rng *rand.Rand) error {
	store := n.MS.(types.Queryable)
	state := n.Model.At(height)
	for name := range n.keys {
		records, exists := state[name]
		if len(n.Model.Keys) == 0 || !exists && n.backend.SkipAbsentStores {
			continue
		}
		key := n.Model.Keys[rng.Intn(len(n.Model.Keys))]
		res := store.Query(abci.RequestQuery{Path: "/" + name + "/key", Data: key, Height: height})
		if !res.IsOK() || res.Height != height || !bytes.Equal(res.Value, records[string(key)]) {
			return fmt.Errorf("%s key %x: got %s at %d (%s), want %s",
				name, key, short(res.Value), res.Height, res.Log, short(records[string(key)]))
		}
		if height != n.MS.LastCommitID().Version {
			continue
		}
		var want kv.Pairs
		for _, k := range sortedKeys(records) {
			if bytes.HasPrefix(k, key[:1]) {
				want.Pairs = append(want.Pairs, kv.Pair{Key: k, Value: records[string(k)]})
			}
		}
		bz, err := want.Marshal()
		if err != nil {
			return err
		}
		res = store.Query(abci.RequestQuery{Path: "/" + name + "/subspace", Data: key[:1], Height: height})
		if !res.IsOK() || !bytes.Equal(res.Value, bz) {
			return fmt.Errorf("%s subspace %x: got %d bytes (%s), want %d",
				name, key[:1], len(res.Value), res.Log, len(bz))
		}
	}
	return nil
}

func (n *Node) check(ms types.MultiStore, state State, rng *rand.Rand) error {
	for name, key := range n.keys {
		if _, exists := state[name]; !exists && n.backend.SkipAbsentStores {
			continue
		}
		if err := CheckStore(ms.GetKVStore(key), state[name], n.Model.Keys, rng); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}
