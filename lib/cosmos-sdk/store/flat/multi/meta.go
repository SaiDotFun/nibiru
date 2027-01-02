package multi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// ActiveKey holds the first height committed on top of the source's last one, as
// uint64 BE. That block's batch writes it. A copy that follows a running IAVL
// store has it too, until HandOff removes it.
func ActiveKey() []byte { return flat.MetaKey("active") }

// RestoredKey identifies state installed from a verified snapshot, without an IAVL switch.
func RestoredKey() []byte { return flat.MetaKey("restore/height") }

// SourceKey holds the IAVL commit info of the last height whose app hash came
// from IAVL. The import writes it, and HandOff moves it forward.
func SourceKey() []byte { return flat.MetaKey("import/source") }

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

// ErrCommitInfoNotFound means the requested height has no commit record.
var ErrCommitInfoNotFound = errors.New("no commit info found")

func getCommitInfo(db pebble.Reader, height int64) (*types.CommitInfo, error) {
	info, err := readCommitInfo(db, history.CommitInfoKey(height))
	if err == nil && info == nil {
		err = ErrCommitInfoNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("commit info for height %d: %w", height, err)
	}
	return info, nil
}

// readCommitInfo returns nil if the record does not exist.
func readCommitInfo(db pebble.Reader, key []byte) (*types.CommitInfo, error) {
	value, err := get(db, key)
	if err != nil || value == nil {
		return nil, err
	}
	info := &types.CommitInfo{}
	if err := info.Unmarshal(value); err != nil {
		return nil, fmt.Errorf("%w: %w", flat.ErrCorrupt, err)
	}
	return info, nil
}

// CommittedValue reads the latest committed state before mounted stores
// have loaded. A pending IAVL handoff cannot authorize a later upgrade.
func (s *Store) CommittedValue(store string, key []byte) ([]byte, error) {
	active, err := getHeight(s.db, ActiveKey())
	if err != nil {
		return nil, err
	}
	if active == 0 {
		restored, err := getHeight(s.db, RestoredKey())
		if err != nil || restored == 0 {
			return nil, err
		}
	}
	return s.LiveValue(store, key)
}

// LiveValue reads the imported layout before the first flat commit.
func (s *Store) LiveValue(store string, key []byte) ([]byte, error) {
	return get(s.db, flat.LiveKey(store, key))
}

// HasLiveRecords checks an unmounted store before deleting it.
func (s *Store) HasLiveRecords(store string) (bool, error) {
	prefix := flat.LiveKey(store, nil)
	it, err := s.db.NewIter(nil)
	if err != nil {
		return false, err
	}
	found := it.SeekGE(prefix) && bytes.HasPrefix(it.Key(), prefix)
	return found, it.Close()
}
