// Package history records reverse deltas and reads flat state at any retained
// height.
//
// A reverse record at height J holds a key's state immediately before block J.
// The state at the end of block H is therefore the first record above H, or
// the live record when the key has not changed since. That fallback is only
// valid when every change in (H, tip] is recorded, so readers check the
// persisted coverage first.
package history

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// LatestKey holds the last committed height as uint64 BE. Every block's batch
// writes it, also when the block changed nothing.
func LatestKey() []byte { return flat.MetaKey("commit/latest") }

// CommitInfoKey holds the commit info of one height. The height is 8 bytes and
// "latest" is 6, so the keys cannot collide.
func CommitInfoKey(height int64) []byte {
	return binary.BigEndian.AppendUint64(flat.MetaKey("commit/"), uint64(height))
}

// Coverage is the inclusive range of end-of-block heights that can be read.
// Every change at heights in (Oldest, Tip] has a reverse record.
type Coverage struct {
	Oldest int64
	Tip    int64
}

// ReadCoverage combines the heights published by the commit, prune and
// backfill packages. Pass a snapshot to read them consistently. An absent
// cutoff or oldest height counts as 0; an absent tip is an error.
func ReadCoverage(r pebble.Reader) (Coverage, error) {
	tip, found, err := readHeight(r, LatestKey())
	if err != nil {
		return Coverage{}, err
	}
	if !found {
		return Coverage{}, errors.New("flat: no committed height")
	}
	cutoff, _, err := readHeight(r, flat.MetaKey("prune/cutoff"))
	if err != nil {
		return Coverage{}, err
	}
	oldest, _, err := readHeight(r, flat.MetaKey("backfill/oldest"))
	if err != nil {
		return Coverage{}, err
	}
	oldest = max(oldest, cutoff)
	if oldest > tip {
		return Coverage{}, fmt.Errorf(
			"%w: oldest height %d is above tip %d", flat.ErrCorrupt, oldest, tip)
	}
	return Coverage{Oldest: oldest, Tip: tip}, nil
}

func readHeight(r pebble.Reader, key []byte) (height int64, found bool, err error) {
	value, closer, err := r.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer closer.Close()
	if len(value) != 8 || binary.BigEndian.Uint64(value) > math.MaxInt64 {
		return 0, false, fmt.Errorf("%w: height record %q", flat.ErrCorrupt, key)
	}
	return int64(binary.BigEndian.Uint64(value)), true, nil
}

// Append adds a block's reverse records and changed-key list to batch. It does
// not write live records or coverage. Discard the batch if it returns an error.
func Append(batch *pebble.Batch, delta flat.Delta) error {
	if delta.Height <= 0 {
		return fmt.Errorf("flat: invalid delta height %d", delta.Height)
	}
	for i, store := range delta.Stores {
		if i > 0 && delta.Stores[i-1].Store >= store.Store {
			return fmt.Errorf("flat: delta store %q is out of order", store.Store)
		}
		for j, change := range store.Changes {
			if j > 0 && bytes.Compare(store.Changes[j-1].Key, change.Key) >= 0 {
				return fmt.Errorf(
					"flat: delta key %q/%x is out of order", store.Store, change.Key)
			}
			if equal(change.Old, change.New) {
				return fmt.Errorf(
					"flat: delta key %q/%x did not change", store.Store, change.Key)
			}
			err := batch.Set(
				flat.HistoryKey(store.Store, change.Key, delta.Height),
				flat.EncodeValue(change.Old), nil)
			if err != nil {
				return err
			}
			err = batch.Set(
				flat.ChangedKey(delta.Height, store.Store, change.Key), nil, nil)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func equal(a, b flat.Value) bool {
	return a.Present == b.Present && (!a.Present || bytes.Equal(a.Bytes, b.Bytes))
}
