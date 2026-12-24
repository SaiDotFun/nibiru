package multi

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"

	protoio "github.com/cosmos/gogoproto/io"
	"github.com/cosmos/gogoproto/proto"

	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
)

var _ snapshottypes.VerifiedSnapshotter = (*Store)(nil)

// SnapshotFormat implements snapshottypes.VerifiedSnapshotter.
func (s *Store) SnapshotFormat() uint32 { return snapshot.Format }

// Snapshot writes the stores that were committed at height. It fails if their
// records do not produce the app hash of that height, or if the next header
// carries an IAVL hash, because then nobody could verify the snapshot.
func (s *Store) Snapshot(height uint64, w protoio.Writer) error {
	if err := s.readers.startScan(); err != nil {
		return err
	}
	defer s.readers.scans.Done()
	source, err := readCommitInfo(s.db, SourceKey())
	if err != nil {
		return fmt.Errorf("import source: %w", err)
	}
	if source != nil && int64(height) <= source.Version {
		return fmt.Errorf("no flat snapshot of height %d: blocks up to %d were committed on IAVL",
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
	return snapshot.Export(stoppableWriter{w, &s.readers}, reader, names, info.Hash())
}

// stoppableWriter ends an export at its next record once the Store closes, so
// that a node need not finish a snapshot before it stops.
type stoppableWriter struct {
	protoio.Writer
	readers *readers
}

func (w stoppableWriter) WriteMsg(msg proto.Message) error {
	if w.readers.isClosed() {
		return errClosed
	}
	return w.Writer.WriteMsg(msg)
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

// RestoreBlockTime fills in the timestamp that cannot be derived from the
// restored records. Only the verified light client header can supply it.
func (s *Store) RestoreBlockTime(height int64, hash []byte, timestamp time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.lastCommitInfo
	if info == nil || height <= 0 || height != s.tip || info.Version != height ||
		len(hash) == 0 || !bytes.Equal(info.Hash(), hash) {
		return fmt.Errorf("snapshot at height %d does not match the restored state", height)
	}
	if timestamp.UnixNano() <= 0 {
		return fmt.Errorf("invalid block time at snapshot height %d", height)
	}
	if !info.Timestamp.IsZero() {
		if !info.Timestamp.Equal(timestamp) {
			return fmt.Errorf("conflicting block time at snapshot height %d", height)
		}
		return nil
	}
	next := *info
	next.Timestamp = timestamp.UTC()
	raw, err := next.Marshal()
	if err != nil {
		return err
	}
	if err := s.db.Set(history.CommitInfoKey(height), raw, pebble.Sync); err != nil {
		return err
	}
	s.lastCommitInfo = &next
	return nil
}
