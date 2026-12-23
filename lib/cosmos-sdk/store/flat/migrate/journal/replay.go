package journal

import (
	"bytes"
	"context"
	"fmt"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// pruneEvery is how often replayed entries are dropped. The rest stay, so the
// journal is not synced a second time for every block.
const pruneEvery = 256

// Target is the store being brought up to date. Commit must be durable and
// atomic, because LastCommitID is the only record of replay progress.
type Target interface {
	LastCommitID() types.CommitID
	CacheMultiStore() types.CacheMultiStore
	SetCommitHeader(tmproto.Header)
	Commit() types.CommitID
}

// Replayer applies journal entries to a target in height order.
type Replayer struct {
	journal  *Journal
	target   Target
	keys     map[string]types.StoreKey
	imported types.CommitID
}

// NewReplayer replays into target, which was imported from the source at the
// commit imported (the source's own app hash, not the target's).
func NewReplayer(j *Journal, target Target, keys []types.StoreKey, imported types.CommitID) *Replayer {
	byName := make(map[string]types.StoreKey, len(keys))
	for _, key := range keys {
		byName[key.Name()] = key
	}
	return &Replayer{journal: j, target: target, keys: byName, imported: imported}
}

// Follow keeps the target caught up until ctx ends or an error makes the copy
// unusable.
func (r *Replayer) Follow(ctx context.Context) error {
	for {
		height := r.target.LastCommitID().Version
		if err := r.journal.Wait(ctx, height); err != nil {
			return err
		}
		if _, err := r.CatchUp(ctx); err != nil {
			return err
		}
	}
}

// CatchUp applies every entry up to the journal's tip and returns the height
// the target reached. Before a handoff, call Ready.
func (r *Replayer) CatchUp(ctx context.Context) (int64, error) {
	height := r.target.LastCommitID().Version
	prev, err := r.journal.At(height)
	if err != nil {
		return height, err
	}
	if height < r.imported.Version ||
		height == r.imported.Version && !bytes.Equal(prev.Root, r.imported.Hash) {
		return height, fmt.Errorf("%w: target at %d does not match the import at %d with app hash %X",
			ErrConflict, height, r.imported.Version, r.imported.Hash)
	}
	for {
		if _, tip, _ := r.journal.Range(); height == tip {
			return height, nil
		}
		if err := ctx.Err(); err != nil {
			return height, err
		}
		e, err := r.journal.At(height + 1)
		if err != nil {
			return height, err
		}
		if err := e.follows(prev); err != nil {
			return height, err
		}
		if err := r.apply(e); err != nil {
			return height, err
		}
		height, prev = height+1, e.identity()
		if height%pruneEvery == 0 {
			if err := r.journal.Prune(height); err != nil {
				return height, err
			}
		}
	}
}

// apply turns store panics into errors, so that a broken copy cannot stop the
// node it runs in.
func (r *Replayer) apply(e Entry) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("journal: replay of height %d: %v", e.Height(), p)
		}
	}()
	if len(e.Stores) != len(r.keys) {
		return fmt.Errorf("%w: journal has %d stores, target has %d", ErrConflict, len(e.Stores), len(r.keys))
	}
	block := r.target.CacheMultiStore()
	for _, s := range e.Stores {
		key, ok := r.keys[s.Store]
		if !ok {
			return fmt.Errorf("%w: target has no store %q", ErrConflict, s.Store)
		}
		store := block.GetKVStore(key)
		for _, w := range s.Writes {
			if w.New.Present {
				store.Set(w.Key, w.New.Bytes)
			} else {
				store.Delete(w.Key)
			}
		}
	}
	r.target.SetCommitHeader(e.Header)
	block.Write()
	if got := r.target.Commit().Version; got != e.Height() {
		return fmt.Errorf("%w: target committed %d instead of %d", ErrConflict, got, e.Height())
	}
	return nil
}

// Ready returns nil if the target holds exactly the state of last, the source's
// final commit before the switch, with no block missing since the import. Call
// it once the source has stopped. It compares heights, app hashes and the
// journal's chain of blocks. It does not rescan the records.
func (r *Replayer) Ready(last types.CommitID) error {
	if err := r.journal.Err(); err != nil {
		return err
	}
	height := r.target.LastCommitID().Version
	if height != last.Version {
		return fmt.Errorf("%w: target is at %d, source stopped at %d", ErrGap, height, last.Version)
	}
	root := r.imported.Hash // nothing to replay: the import is the last commit
	if height != r.imported.Version {
		e, err := r.journal.At(height)
		if err != nil {
			return err
		}
		root = e.Root
	}
	if len(root) == 0 || !bytes.Equal(root, last.Hash) {
		return fmt.Errorf("%w: target was built from app hash %X at %d, source has %X",
			ErrConflict, root, height, last.Hash)
	}
	return nil
}
