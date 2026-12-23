package multi

import (
	"errors"
	"fmt"

	protoio "github.com/cosmos/gogoproto/io"

	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var _ snapshottypes.VerifiedSnapshotter = (*Store)(nil)

// SnapshotFormat implements snapshottypes.VerifiedSnapshotter.
func (s *Store) SnapshotFormat() uint32 { return snapshot.Format }

// Snapshot writes the stores that were committed at height. It fails if their
// records do not produce the app hash of that height.
//
// An imported store has no snapshot at its import height. The next block's
// header carries the source's hash, so no joining node could verify it.
func (s *Store) Snapshot(height uint64, w protoio.Writer) error {
	value, err := get(s.db, flat.MetaKey("import/source"))
	if err != nil {
		return err
	}
	var source types.CommitInfo
	if err := source.Unmarshal(value); err != nil {
		return fmt.Errorf("import source: %w: %w", flat.ErrCorrupt, err)
	}
	if value != nil && height <= uint64(source.Version) {
		return fmt.Errorf("no snapshot at height %d: the store was imported at %d",
			height, source.Version)
	}
	reader, err := s.readers.pin(s.db, int64(height))
	if err != nil {
		return err
	}
	defer s.readers.release(reader.handle)
	info, err := s.GetCommitInfo(int64(height))
	if err != nil {
		return err
	}
	names := make([]string, len(info.StoreInfos))
	for i, store := range info.StoreInfos {
		names[i] = store.Name
	}
	return snapshot.Export(w, reader, names, info.Hash())
}

// Restore fails: without a trusted app hash the records cannot be checked. The
// snapshot manager calls RestoreVerified instead.
func (s *Store) Restore(uint64, uint32, protoio.Reader) (snapshottypes.SnapshotItem, error) {
	return snapshottypes.SnapshotItem{}, errors.New("the flat store restores only with a trusted app hash")
}

// RestoreVerified installs a snapshot in an empty database and loads it, so
// that the extensions that follow can read the state.
func (s *Store) RestoreVerified(
	height uint64, appHash []byte, dir string, r protoio.Reader,
) (snapshottypes.SnapshotItem, error) {
	next, err := snapshot.Restore(s.db, dir, int64(height), appHash, r, commitRecords)
	if err != nil {
		return next, err
	}
	if err := s.load(int64(height), nil); err != nil {
		_, discardErr := snapshot.DiscardUnfinished(s.db)
		return next, errors.Join(fmt.Errorf("load restored state: %w", err), discardErr)
	}
	return next, nil
}

// FinishRestore implements snapshottypes.VerifiedSnapshotter.
func (s *Store) FinishRestore() error { return snapshot.Finish(s.db) }
