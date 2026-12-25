package multi

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/delta"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// LoadLatestVersion implements types.CommitMultiStore.
func (s *Store) LoadLatestVersion() error { return s.LoadLatestVersionAndUpgrade(nil) }

// LoadLatestVersionAndUpgrade implements types.CommitMultiStore.
func (s *Store) LoadLatestVersionAndUpgrade(upgrades *types.StoreUpgrades) error {
	if err := s.discardUnfinishedRestore(); err != nil {
		return err
	}
	latest, err := getHeight(s.db, history.LatestKey())
	if err != nil {
		return err
	}
	return s.load(latest, upgrades)
}

// LoadVersion implements types.CommitMultiStore.
func (s *Store) LoadVersion(version int64) error { return s.LoadVersionAndUpgrade(version, nil) }

// LoadVersionAndUpgrade opens a retained height. Upgrades become writes of the
// next block: they reach the disk with its Commit, so a restart before that
// applies them again from the same state.
func (s *Store) LoadVersionAndUpgrade(version int64, upgrades *types.StoreUpgrades) error {
	if err := s.discardUnfinishedRestore(); err != nil {
		return err
	}
	return s.load(version, upgrades)
}

// discardUnfinishedRestore empties the database if a state-sync restore stopped
// before its extensions were done.
func (s *Store) discardUnfinishedRestore() error {
	discarded, err := snapshot.DiscardUnfinished(s.db)
	if discarded {
		s.logger.Info("discarded an unfinished snapshot restore")
	}
	return err
}

func (s *Store) load(version int64, upgrades *types.StoreUpgrades) error {
	tip, err := getHeight(s.db, history.LatestKey())
	if err != nil {
		return err
	}
	var reader flat.Reader = emptyReader{}
	if tip == 0 && version == 0 {
		err = requireEmpty(s.db)
	} else {
		reader, err = s.readers.pin(s.db, version)
	}
	if err != nil {
		return fmt.Errorf("load height %d: %w", version, err)
	}
	source, err := readCommitInfo(s.db, SourceKey())
	if err != nil {
		return fmt.Errorf("import source: %w", err)
	}
	info := &types.CommitInfo{}
	if version != 0 {
		if info, err = s.GetCommitInfo(version); err != nil {
			return err
		}
	}
	var sourceID types.CommitID
	if source != nil {
		sourceID = source.CommitID()
	}
	replayBase := sourceID.Version
	if source == nil {
		// A join at S can lack block S. Keep the first locally executed
		// block and its validators for a copy made at or after S+1.
		joined, err := getHeight(s.db, RestoredKey())
		if err != nil {
			return err
		}
		if joined > tip {
			return fmt.Errorf("snapshot height %d exceeds tip %d", joined, tip)
		}
		if joined > 0 {
			replayBase = joined + 1
		}
	}
	summaries, err := s.summariesAt(info, tip, sourceID.Version)
	if err != nil {
		return fmt.Errorf("load height %d: %w", version, err)
	}

	if version < sourceID.Version {
		s.logger.Info("WARNING: this height was committed on IAVL, so its flat records are not checked",
			"height", version, "last_iavl_height", sourceID.Version)
	}

	committed := map[string]bool{}
	for _, store := range info.StoreInfos {
		committed[store.Name] = true
	}
	for key, typ := range s.mounts {
		name := key.Name()
		if typ == types.StoreTypeIAVL && version != 0 && !committed[name] &&
			!upgrades.IsAdded(name) && upgrades.RenamedFrom(name) == "" {
			return fmt.Errorf("store %s does not exist at height %d; "+
				"new stores should be added using StoreUpgrades", name, version)
		}
	}
	block := delta.NewBlock(reader)
	removed, err := s.upgrade(block, reader, committed, upgrades)
	if err != nil {
		return fmt.Errorf("upgrade stores at height %d: %w", version, err)
	}

	if s.interBlockCache != nil {
		s.interBlockCache.Reset() // it may hold values of another height
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stores = make(map[types.StoreKey]types.CommitKVStore, len(s.mounts))
	for key, typ := range s.mounts {
		if typ != types.StoreTypeIAVL {
			s.stores[key] = newMemoryStore(typ)
			continue
		}
		s.stores[key] = newWorkingStore(s, key.Name())
		if s.interBlockCache != nil {
			s.stores[key] = s.interBlockCache.GetStoreCache(key, s.stores[key])
		}
	}
	s.block.Store(block)
	s.latest = nil
	if version > 0 && version == tip {
		s.latest = reader
	}
	s.summaries, s.prepared, s.removed = summaries, nil, removed
	s.replayBase = replayBase
	s.source, s.tip, s.lastCommitInfo = sourceID, tip, info
	return nil
}

// summariesAt returns the summary of every store with records at info's
// height. On the way down from tip it checks them against every commit info:
// a damaged record can cancel out between two heights. Below source, the last
// height committed on IAVL, commit info may have IAVL hashes, which say nothing
// about flat records.
func (s *Store) summariesAt(
	info *types.CommitInfo, tip, source int64,
) (map[string]lthash.Summary, error) {
	summaries, err := storedSummaries(s.db)
	if err != nil {
		return nil, err
	}
	for height := tip; height > info.Version; height-- {
		if height >= source {
			committed, err := s.GetCommitInfo(height)
			if err != nil {
				return nil, err
			}
			if err := checkSummaries(committed, summaries); err != nil {
				return nil, err
			}
		}
		net, err := s.blockDelta(height)
		if err != nil {
			return nil, err
		}
		undo(net, summaries)
	}
	if info.Version < source {
		return summaries, nil
	}
	return summaries, checkSummaries(info, summaries)
}

func storedSummaries(db *pebble.DB) (summaries map[string]lthash.Summary, err error) {
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSSummary},
		UpperBound: []byte{flat.NSSummary + 1},
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	summaries = map[string]lthash.Summary{}
	for it.First(); it.Valid(); it.Next() {
		name := string(it.Key()[1:])
		if summaries[name], err = lthash.Decode(it.Value()); err != nil {
			return nil, fmt.Errorf("summary of store %s: %w", name, err)
		}
	}
	return summaries, it.Error()
}

func checkSummaries(info *types.CommitInfo, summaries map[string]lthash.Summary) error {
	for _, store := range info.StoreInfos {
		sum := summaries[store.Name]
		if hash := sum.Checksum(); !bytes.Equal(hash[:], store.CommitId.Hash) {
			return fmt.Errorf("%w: summary of store %s does not match height %d",
				flat.ErrCorrupt, store.Name, info.Version)
		}
	}
	return nil
}

// blockDelta reads back the net change that the block at height made.
func (s *Store) blockDelta(height int64) (net flat.Delta, err error) {
	reader, err := history.NewReader(s.db, height)
	if err != nil {
		return flat.Delta{}, err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	return reader.Delta()
}

// undo swaps the old and new state of every change and updates the summaries.
func undo(net flat.Delta, summaries map[string]lthash.Summary) {
	for _, store := range net.Stores {
		for i, change := range store.Changes {
			store.Changes[i].Old, store.Changes[i].New = change.New, change.Old
		}
		sum := summaries[store.Store]
		sum.Apply(store)
		summaries[store.Store] = sum
	}
}

// upgrade writes the store upgrades into block and returns the names of the
// stores to drop with the next commit.
//
// shortcut: a deleted or renamed store passes through memory. Delete stores in
// steps if one ever has too many records for that.
func (s *Store) upgrade(
	block *delta.Block, committed flat.Reader, existing map[string]bool, upgrades *types.StoreUpgrades,
) (map[string]bool, error) {
	removed := map[string]bool{}
	if upgrades == nil {
		return removed, nil
	}
	clearStore := func(name string) error {
		return scan(committed, name, func(key, _ []byte) { block.Delete(name, key) })
	}

	// Clear first, then copy from the committed state, so that the order of
	// renames does not matter. An added store starts empty even if an earlier
	// version dropped it without deleting its records.
	for _, name := range upgrades.Added {
		if !existing[name] {
			if err := clearStore(name); err != nil {
				return nil, err
			}
		}
	}
	for _, name := range upgrades.Deleted {
		if err := clearStore(name); err != nil {
			return nil, err
		}
		removed[name] = true
	}
	renamed := map[string]bool{}
	for _, rename := range upgrades.Renamed {
		renamed[rename.OldKey] = true
	}
	targets := map[string]bool{}
	for _, rename := range upgrades.Renamed {
		from, to := rename.OldKey, rename.NewKey
		switch {
		case !existing[from]:
			return nil, fmt.Errorf("cannot rename store %s: it does not exist", from)
		case existing[to] && !renamed[to], targets[to]:
			return nil, fmt.Errorf("cannot rename store %s to %s: that store has records", from, to)
		case s.mounts[s.keysByName[to]] != types.StoreTypeIAVL || s.keysByName[to] == nil:
			return nil, fmt.Errorf("cannot rename store %s to %s: that store is not mounted", from, to)
		}
		targets[to] = true
		for _, name := range []string{from, to} {
			if err := clearStore(name); err != nil {
				return nil, err
			}
		}
	}
	for _, rename := range upgrades.Renamed {
		err := scan(committed, rename.OldKey, func(key, value []byte) {
			block.Set(rename.NewKey, key, value)
		})
		if err != nil {
			return nil, err
		}
	}
	return removed, nil
}

// scan calls f with a copy of every record of a store.
func scan(r flat.Reader, store string, f func(key, value []byte)) (err error) {
	it, err := r.Iterator(store, nil, nil, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ; it.Valid(); it.Next() {
		f(slices.Clone(it.Key()), slices.Clone(it.Value()))
	}
	return it.Error()
}

// RollbackToVersion makes target the latest height and reloads it. Each undone
// block is one synced batch, so an interrupted rollback leaves a complete
// height at or above target and can be run again.
//
// The mounted stores must be those of target. To cross an upgrade that changed
// them, mount the old stores and call this without loading first. The rollback
// command loads first, so it cannot do that.
func (s *Store) RollbackToVersion(target int64) error {
	if target <= 0 {
		return fmt.Errorf("invalid rollback height target: %d", target)
	}
	tip, err := getHeight(s.db, history.LatestKey())
	if err != nil {
		return err
	}
	if target > tip {
		return fmt.Errorf("roll back to height %d, latest %d: %w", target, tip, flat.ErrFutureHeight)
	}
	source, err := readCommitInfo(s.db, SourceKey())
	if err != nil {
		return fmt.Errorf("import source: %w", err)
	}
	if source != nil && target < source.Version {
		return fmt.Errorf("roll back to height %d: blocks up to %d were committed on IAVL",
			target, source.Version)
	}
	// Drop a pass that is due for the current tip: it could prune the target.
	s.pruneMu.Lock()
	s.resetPruner()
	s.pruneMu.Unlock()
	var release func()
	err = s.withPruner(func(p *prune.Pruner) error {
		release, err = p.Pin(target)
		return err
	})
	if err != nil {
		return fmt.Errorf("roll back to height %d: %w", target, err)
	}
	defer release()
	reader, err := s.readers.pin(s.db, target) // checks that target is covered
	if err != nil {
		return fmt.Errorf("roll back to height %d: %w", target, err)
	}
	s.readers.release(reader.handle)
	// Compute the target's hashes before the first write, so that a rollback
	// that cannot finish changes nothing.
	info, err := s.GetCommitInfo(target)
	if err != nil {
		return err
	}
	if _, err := s.summariesAt(info, tip, 0); err != nil {
		return fmt.Errorf("roll back to height %d: %w", target, err)
	}
	if err := s.CheckStoreLayout(target); err != nil {
		return err
	}

	summaries, err := storedSummaries(s.db)
	if err != nil {
		return err
	}
	for height := tip; height > target; height-- {
		if err := s.rollBackBlock(height, summaries); err != nil {
			return fmt.Errorf("roll back height %d: %w", height, err)
		}
	}
	return s.LoadLatestVersion()
}

func (s *Store) rollBackBlock(height int64, summaries map[string]lthash.Summary) error {
	info, err := s.GetCommitInfo(height - 1)
	if err != nil {
		return err
	}
	net, err := s.blockDelta(height)
	if err != nil {
		return err
	}
	undo(net, summaries)
	if err := checkSummaries(info, summaries); err != nil {
		return err
	}

	batch := s.db.NewBatch()
	defer batch.Close()
	if err := putLive(batch, net.Stores, summaries); err != nil {
		return err
	}
	for _, store := range net.Stores {
		for _, change := range store.Changes {
			if err := batch.Delete(flat.HistoryKey(store.Store, change.Key, height), nil); err != nil {
				return err
			}
			if err := batch.Delete(flat.ChangedKey(height, store.Store, change.Key), nil); err != nil {
				return err
			}
		}
	}
	if err := batch.Delete(history.CommitInfoKey(height), nil); err != nil {
		return err
	}
	active, err := getHeight(s.db, ActiveKey())
	if err != nil {
		return err
	}
	if active == height {
		if err := batch.Delete(ActiveKey(), nil); err != nil {
			return err
		}
	}
	if err := batch.Set(history.LatestKey(), encodeHeight(height-1), nil); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}
