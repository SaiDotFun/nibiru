// Package verify checks a flat database while its node runs, so that a switch
// to it waits only for the last blocks.
//
// Checkpoint compares every record of a database checkpoint with the stored
// summaries and the commit info, and returns a Mark for its height. Advance
// moves the mark forward one block at a time, reading only the records that the
// blocks changed. Before the switch, the caller advances the mark to the last
// block and compares its height with the one it switches at. It must not compare
// Hash with the store's last commit ID, which is the IAVL one until the first
// flat commit.
//
// Advance does not read records that no block changed after the checkpoint.
package verify

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// ErrNoMark means that no usable mark exists and Checkpoint must run: none was
// saved, the database was rolled back past it, or the history after it is gone.
var ErrNoMark = errors.New("flat: no verified height to continue from")

// Mark records that the state at Height matches its commit info.
type Mark struct {
	Height    int64                     `json:"height"`
	Hash      []byte                    `json:"hash"` // hash of the commit info stored for Height
	Summaries map[string]lthash.Summary `json:"summaries"`
}

// Checkpoint checks the whole state at the last commit, hashing on workers
// goroutines. It works on a Pebble checkpoint inside dir, so commits and pruning
// continue meanwhile and the node's block cache is left alone. dir should be on
// the database's file system, or files are copied instead of linked. The
// checkpoint is removed at the end; one left by a killed process is replaced.
func Checkpoint(ctx context.Context, db *pebble.DB, dir string, workers int) (mark *Mark, err error) {
	path := filepath.Join(dir, "flat-verify-checkpoint")
	if err := os.RemoveAll(path); err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(path)) }()
	if err := db.Checkpoint(path); err != nil {
		return nil, fmt.Errorf("create checkpoint: %w", err)
	}
	copied, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("open checkpoint: %w", err)
	}
	defer func() { err = errors.Join(err, copied.Close()) }()

	return Check(ctx, copied, workers)
}

// Check is Checkpoint for a reader that no longer changes, such as a snapshot.
// A snapshot held for a whole scan keeps Pebble from dropping replaced records,
// so prefer Checkpoint on a running node.
func Check(ctx context.Context, db pebble.Reader, workers int) (*Mark, error) {
	height, err := latest(db)
	if err != nil {
		return nil, err
	}
	info, err := commitInfo(db, height)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("%w: no commit info for height %d", flat.ErrCorrupt, height)
	}
	summaries, err := lthash.CheckLive(ctx, db, workers)
	if err != nil {
		return nil, fmt.Errorf("height %d: %w", height, err)
	}
	if err := matches(info, summaries); err != nil {
		return nil, err
	}
	return &Mark{Height: height, Hash: info.Hash(), Summaries: summaries}, nil
}

// Advance checks each block after the mark up to the last commit at the time of
// the call. It reads a block's old and new records back from the database and
// requires the resulting summaries to match the block's commit info. On an
// error the mark stays at the last block that passed. flat.ErrCorrupt means the
// next block is wrong, and ErrNoMark that Checkpoint must run again.
func (m *Mark) Advance(ctx context.Context, db *pebble.DB) error {
	info, err := commitInfo(db, m.Height)
	if err != nil {
		return err
	}
	if info == nil || !bytes.Equal(info.Hash(), m.Hash) {
		return fmt.Errorf("%w: height %d is no longer the verified commit", ErrNoMark, m.Height)
	}
	tip, err := latest(db)
	if err != nil {
		return err
	}
	for m.Height < tip {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.next(db); err != nil {
			return fmt.Errorf("verify height %d: %w", m.Height+1, err)
		}
	}
	return nil
}

func (m *Mark) next(db *pebble.DB) (err error) {
	height := m.Height + 1
	// Read this before the reader pins its snapshot. Pruning removes both, so if
	// the reader still finds the height, missing commit info is not pruning.
	info, err := commitInfo(db, height)
	if err != nil {
		return err
	}
	reader, err := history.NewReader(db, height)
	if errors.Is(err, flat.ErrPruned) || errors.Is(err, flat.ErrFutureHeight) {
		return fmt.Errorf("%w: %w", ErrNoMark, err)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	delta, err := reader.Delta()
	if errors.Is(err, flat.ErrPruned) {
		return fmt.Errorf("%w: %w", ErrNoMark, err)
	}
	if err != nil {
		return err
	}
	if info == nil {
		return fmt.Errorf("%w: no commit info", flat.ErrCorrupt)
	}
	summaries := maps.Clone(m.Summaries)
	for _, store := range delta.Stores {
		sum := summaries[store.Store]
		sum.Apply(store)
		summaries[store.Store] = sum
	}
	if err := matches(info, summaries); err != nil {
		return err
	}
	m.Height, m.Hash, m.Summaries = height, info.Hash(), summaries
	return nil
}

// matches compares summaries with the store hashes in info. A summary that info
// does not list must be empty: the store was deleted. This is stricter than
// multi, which also opens a database whose binary stopped mounting a store
// without deleting it. A copy that follows IAVL never crosses such a change.
func matches(info *types.CommitInfo, summaries map[string]lthash.Summary) error {
	listed := map[string]bool{}
	for _, store := range info.StoreInfos {
		listed[store.Name] = true
		sum := summaries[store.Name]
		if got := sum.Checksum(); !bytes.Equal(got[:], store.CommitId.Hash) {
			return fmt.Errorf("%w: store %q: records give checksum %x, the commit info at height %d %x",
				flat.ErrCorrupt, store.Name, got, info.Version, store.CommitId.Hash)
		}
	}
	for name, sum := range summaries {
		if !listed[name] && sum != (lthash.Summary{}) {
			return fmt.Errorf("%w: store %q has records but is not in the commit info at height %d",
				flat.ErrCorrupt, name, info.Version)
		}
	}
	return nil
}

func markKey() []byte { return flat.MetaKey("verify/mark") }

// Save stores the mark in db, synced, for Load after a restart.
func (m *Mark) Save(db *pebble.DB) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return db.Set(markKey(), raw, pebble.Sync)
}

// Load returns the saved mark, or ErrNoMark.
func Load(db pebble.Reader) (*Mark, error) {
	raw, err := get(db, markKey())
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, ErrNoMark
	}
	mark := new(Mark)
	if err := json.Unmarshal(raw, mark); err != nil {
		return nil, fmt.Errorf("%w: saved mark: %w", flat.ErrCorrupt, err)
	}
	return mark, nil
}

func latest(db pebble.Reader) (int64, error) {
	raw, err := get(db, history.LatestKey())
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, fmt.Errorf("%w: latest height", flat.ErrCorrupt)
	}
	return int64(binary.BigEndian.Uint64(raw)), nil
}

// commitInfo returns nil if db has none for height.
func commitInfo(db pebble.Reader, height int64) (*types.CommitInfo, error) {
	raw, err := get(db, history.CommitInfoKey(height))
	if err != nil || raw == nil {
		return nil, err
	}
	info := new(types.CommitInfo)
	if err := info.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("%w: commit info for height %d: %w", flat.ErrCorrupt, height, err)
	}
	return info, nil
}

// get returns a copy of the value, or nil if the key is absent.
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
