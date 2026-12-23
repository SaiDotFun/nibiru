package multi

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// LatestKey holds the last committed height as uint64 BE. Every block batch
// writes it, also for blocks without changes.
func LatestKey() []byte { return flat.MetaKey("commit/latest") }

// CommitInfoKey holds the types.CommitInfo of one height. Its
// height is 8 bytes and "latest" is 6, so the keys cannot collide.
func CommitInfoKey(height int64) []byte {
	return binary.BigEndian.AppendUint64(flat.MetaKey("commit/"), uint64(height))
}

func encodeHeight(height int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(height))
}

// get returns a copy of the value, or nil if the key does not exist.
func get(db pebble.Reader, key []byte) ([]byte, error) {
	value, closer, err := db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	return append([]byte{}, value...), nil
}

// getHeight returns 0 if the record does not exist.
func getHeight(db pebble.Reader, key []byte) (int64, error) {
	value, err := get(db, key)
	if err != nil || value == nil {
		return 0, err
	}
	if len(value) != 8 || value[0]&0x80 != 0 {
		return 0, fmt.Errorf("height record %q: %w", key, flat.ErrCorrupt)
	}
	return int64(binary.BigEndian.Uint64(value)), nil
}

func getCommitInfo(db pebble.Reader, height int64) (*types.CommitInfo, error) {
	value, err := get(db, CommitInfoKey(height))
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, fmt.Errorf("no commit info found for height %d", height)
	}
	info := &types.CommitInfo{}
	if err := info.Unmarshal(value); err != nil {
		return nil, fmt.Errorf("commit info for height %d: %w", height, err)
	}
	return info, nil
}
