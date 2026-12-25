package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Reuse one private staging directory across kills. Only its flat.db is
// disposable. The marker must reach disk before the first table is written.
func repairScratch(dir, name string) (string, error) {
	root := filepath.Join(dir, name+".tmp")
	marker := filepath.Join(root, "owned")
	if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	if err := requireDir(root); err != nil {
		return "", err
	}
	path := filepath.Join(root, "flat.db")
	if info, err := os.Lstat(marker); os.IsNotExist(err) {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return "", fmt.Errorf("refusing to reuse unmarked %s", path)
		}
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			return "", err
		}
		if err := errors.Join(syncDir(root), syncDir(dir)); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if !info.Mode().IsRegular() || info.Size() != 0 {
		return "", fmt.Errorf("invalid repair marker %s", marker)
	}
	if err := requireDir(path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return path, os.RemoveAll(path)
}

// copyRepairState builds an independent database. Checkpoint alone would
// leave the backup sharing the live store's table files. Copy the entire
// snapshot, including reverse deltas and the durable retention boundaries.
func copyRepairState(ctx context.Context, src pebble.Reader, path string, size uint64, pace *rate.Limiter) (err error) {
	disk := Shadow{dataDir: filepath.Dir(path)}
	if err := disk.checkFree(historyReserve + size); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	dst, err := pebble.Open(path, &pebble.Options{ErrorIfExists: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	coverage, err := history.ReadCoverage(src)
	if err != nil {
		return err
	}
	it, err := src.NewIter(nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	batch := dst.NewBatch()
	defer batch.Close()
	for ok := it.First(); ok; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if key := it.Key(); len(key) > 0 && key[0] == flat.NSChanged {
			if err := checkReverse(src, key, coverage); err != nil {
				return err
			}
		}
		value, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if pace != nil {
			for left := len(it.Key()) + len(value); left > 0; {
				n := min(left, pace.Burst())
				if err := pace.WaitN(ctx, n); err != nil {
					return err
				}
				left -= n
			}
		}
		if err := batch.Set(it.Key(), value, nil); err != nil {
			return err
		}
		if batch.Len() >= 4<<20 {
			if err := disk.checkFree(historyReserve + uint64(batch.Len())); err != nil {
				return err
			}
			if err := batch.Commit(pebble.Sync); err != nil {
				return err
			}
			batch.Reset()
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	if err := disk.checkFree(historyReserve + uint64(batch.Len())); err != nil {
		return err
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	if err := dst.Flush(); err != nil {
		return err
	}
	return syncDir(path)
}

// A missing reverse record would silently return a newer value on restore.
// Ignore unpublished spans and the boundary, whose predecessor has expired.
func checkReverse(src pebble.Reader, key []byte, coverage history.Coverage) error {
	reverse, err := prune.HistoryKeyOf(key)
	if err != nil {
		return err
	}
	height := int64(binary.BigEndian.Uint64(key[1:9]))
	if height <= coverage.Oldest || height > coverage.Tip {
		return nil
	}
	value, closer, err := src.Get(reverse)
	if errors.Is(err, pebble.ErrNotFound) {
		return fmt.Errorf("%w: missing reverse record at height %d", flat.ErrCorrupt, height)
	}
	if err != nil {
		return err
	}
	_, err = flat.DecodeValue(value)
	return errors.Join(err, closer.Close())
}

// checkRepairState reads the copy after close. It does not authorize replay.
// The caller must bind the result to the next committed header.
func checkRepairState(ctx context.Context, path string) (id types.CommitID, err error) {
	if err := requireDir(path); err != nil {
		return id, err
	}
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	if err != nil {
		return id, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	first, err := flatswitch.Recorded(db)
	if err != nil {
		return id, err
	}
	key := multi.ActiveKey()
	if first == 0 {
		key = multi.RestoredKey()
	}
	active, closer, err := db.Get(key)
	if err != nil {
		return id, err
	}
	valid := first > 1 && len(active) == 8 && binary.BigEndian.Uint64(active) == uint64(first)
	if first == 0 && len(active) == 8 {
		joined := int64(binary.BigEndian.Uint64(active))
		first = joined + 1
		valid = joined > 0 && first > joined
	}
	if err := closer.Close(); err != nil {
		return id, err
	}
	if !valid {
		return id, errors.New("repair copy has no matching flat activation")
	}
	levels, err := db.SSTables()
	if err != nil {
		return id, err
	}
	for name := range historyOnly(levels) {
		if _, err := readTable(ctx, filepath.Join(path, name), nil); err != nil {
			return id, err
		}
	}
	mark, err := verify.Check(ctx, db, 1)
	if err != nil {
		return id, err
	}
	if mark.Height < first {
		return id, fmt.Errorf("repair height %d precedes activation %d", mark.Height, first)
	}
	return types.CommitID{Version: mark.Height, Hash: bytes.Clone(mark.Hash)}, nil
}

const rescueName = "flat-recovery"

// restoreRepairState never moves the active database until its replacement
// has been checked on disk and the block store has authenticated its height.
// A stop after preserveCopy leaves the independent copy in place for retry.
func (s *Shadow) restoreRepairState(ctx context.Context, replay ReplayCheck) (err error) {
	if replay == nil {
		return errors.New("cannot verify the repair against the block store")
	}
	src := s.path(rescueName)
	if err := requireDir(src); err != nil {
		return err
	}
	backup, err := pebble.Open(src, &pebble.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, backup.Close()) }()
	path, err := repairScratch(s.dataDir, "flat-restore")
	if err != nil {
		return err
	}
	defer os.RemoveAll(path)
	if err := copyRepairState(ctx, backup, path, backup.Metrics().DiskSpaceUsage(), nil); err != nil {
		return err
	}
	id, err := checkRepairState(ctx, path)
	if err != nil {
		return err
	}
	if err := replay(id.Version+1, nil, id.Hash); err != nil {
		return fmt.Errorf("authenticate repair at height %d: %w", id.Version, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.preserveCopy(true); err != nil {
		return err
	}
	if err := os.Rename(path, s.path(flatName)); err != nil {
		return err
	}
	if err := syncDir(s.dataDir); err != nil {
		return err
	}
	s.logger.Info("restored verified flat state before replay", "height", id.Version)
	return nil
}

func requireDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		return fmt.Errorf("%s is not a directory itself (%s), so its data is kept", path, info.Mode().Type())
	}
	return err
}
