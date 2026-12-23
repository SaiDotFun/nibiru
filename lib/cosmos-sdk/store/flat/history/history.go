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

const (
	metaOldest = "history/oldest"
	metaTip    = "history/tip"
)

// Coverage is the inclusive range of end-of-block heights that can be read.
// Every change at heights in (Oldest, Tip] has a reverse record.
type Coverage struct {
	Oldest int64
	Tip    int64
}

// SetTip records the last committed height. Write it in the batch that holds
// the block's live records and reverse delta, including for empty blocks.
func SetTip(batch *pebble.Batch, height int64) error {
	return setHeight(batch, metaTip, height)
}

// SetOldest records the oldest readable height. Raise it durably before
// deleting history. Lower it only with or after the records it promises.
func SetOldest(batch *pebble.Batch, height int64) error {
	return setHeight(batch, metaOldest, height)
}

func setHeight(batch *pebble.Batch, name string, height int64) error {
	if height < 0 {
		return fmt.Errorf("flat: negative height %d for %s", height, name)
	}
	value := binary.BigEndian.AppendUint64(nil, uint64(height))
	return batch.Set(flat.MetaKey(name), value, nil)
}

// ReadCoverage returns the persisted coverage, or ErrPruned when none has been
// published.
func ReadCoverage(r pebble.Reader) (Coverage, error) {
	oldest, err := readHeight(r, metaOldest)
	if err != nil {
		return Coverage{}, err
	}
	tip, err := readHeight(r, metaTip)
	if err != nil {
		return Coverage{}, err
	}
	if oldest > tip {
		return Coverage{}, fmt.Errorf(
			"%w: oldest height %d is above tip %d", flat.ErrCorrupt, oldest, tip)
	}
	return Coverage{Oldest: oldest, Tip: tip}, nil
}

func readHeight(r pebble.Reader, name string) (int64, error) {
	value, closer, err := r.Get(flat.MetaKey(name))
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, fmt.Errorf("%w: %s is not recorded", flat.ErrPruned, name)
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(value) != 8 || binary.BigEndian.Uint64(value) > math.MaxInt64 {
		return 0, fmt.Errorf("%w: %s", flat.ErrCorrupt, name)
	}
	return int64(binary.BigEndian.Uint64(value)), nil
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
