package multi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/cosmos/gogoproto/proto"

	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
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

type snapshotHeader struct {
	height    int64
	hash      []byte
	timestamp time.Time
}

// SetSnapshotHeader records the verified block time at height and the app
// hash from its successor. State sync supplies them before applying chunks.
func (s *Store) SetSnapshotHeader(height int64, hash []byte, stamp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshotHeader = snapshotHeader{height, bytes.Clone(hash), stamp.UTC()}
}

// snapshotRecords commits the verified time in the same ingest as the records.
// The snapshot manager may start reading before BFT verifies the header, so
// check it here after decoding the stream and before publishing any state.
func (s *Store) snapshotRecords(info types.CommitInfo) ([]snapshot.Record, error) {
	s.mu.RLock()
	header := s.snapshotHeader
	s.mu.RUnlock()
	if info.Version != header.height || !bytes.Equal(info.Hash(), header.hash) || header.timestamp.UnixNano() <= 0 {
		return nil, fmt.Errorf("missing or inconsistent verified header at snapshot height %d", info.Version)
	}
	info.Timestamp = header.timestamp
	records, err := commitRecords(info)
	if err != nil {
		return nil, err
	}
	return append(records, snapshot.Record{Key: RestoredKey(), Value: encodeHeight(info.Version)}), nil
}

// RestoreVerified installs a snapshot in an empty database and loads it, so
// that the extensions that follow can read the state.
func (s *Store) RestoreVerified(
	height uint64, appHash []byte, dir string, r protoio.Reader,
) (snapshottypes.SnapshotItem, error) {
	next, err := snapshot.Restore(s.db, dir, int64(height), appHash, r, s.snapshotRecords)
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

// RestoredCommit returns the commit that this store got from a complete restore,
// extensions included, or none. The hash is only known while that commit is the
// latest, which is the only time that state sync asks.
func (s *Store) RestoredCommit() (types.CommitID, error) {
	value, closer, err := s.db.Get(RestoredKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return types.CommitID{}, nil
	} else if err != nil {
		return types.CommitID{}, err
	}
	defer closer.Close()
	if len(value) != 8 {
		return types.CommitID{}, fmt.Errorf("invalid restored height %X", value)
	}
	if unfinished, err := snapshot.Unfinished(s.db); err != nil || unfinished {
		return types.CommitID{}, err
	}
	id := types.CommitID{Version: int64(binary.BigEndian.Uint64(value))}
	if last := s.LastCommitID(); last.Version == id.Version {
		id = last
	}
	return id, nil
}
