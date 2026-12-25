package multi

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
)

func TestSnapshotRestore(t *testing.T) {
	source := load(t, newDB(t), "acc", "bank", "empty")
	set(source, "acc", "a", "1")
	set(source, "bank", "a", "1")
	want := commit(t, source)
	set(source, "bank", "a", "later")
	commit(t, source)

	var stream bytes.Buffer
	require.NoError(t, source.Snapshot(1, protoio.NewDelimitedWriter(&stream)))
	require.Error(t, source.Snapshot(3, protoio.NewDelimitedWriter(&bytes.Buffer{})))

	// Restore ingests tables from disk, so this database is on disk too.
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	restore := func(s *Store, appHash []byte) error {
		_, err := s.RestoreVerified(1, appHash, t.TempDir(),
			protoio.NewDelimitedReader(bytes.NewReader(stream.Bytes()), 1<<20))
		return err
	}
	target := load(t, db, "acc", "bank", "empty")
	require.ErrorIs(t, restore(target, []byte("wrong")), snapshot.ErrAppHash)
	require.Zero(t, target.LatestVersion())

	// No verified timestamp or a mismatched header must leave the database empty.
	stamp := time.Unix(1800000000, 123).UTC()
	for _, header := range []snapshotHeader{{}, {2, want.Hash, stamp}, {1, []byte("wrong"), stamp}, {1, want.Hash, time.Time{}}} {
		target.SetSnapshotHeader(header.height, header.hash, header.timestamp)
		require.ErrorContains(t, restore(target, want.Hash), "verified header")
		target = load(t, db, "acc", "bank", "empty")
		require.Zero(t, target.LatestVersion())
	}

	// The process stops before the extensions are restored.
	target.SetSnapshotHeader(1, want.Hash, stamp)
	require.NoError(t, restore(target, want.Hash))
	require.Equal(t, want, target.LastCommitID())
	target = load(t, db, "acc", "bank", "empty")
	require.Zero(t, target.LatestVersion(), "unfinished state must not load")
	require.Zero(t, target.ReplayBaseHeight())
	requireState(t, state{"acc": {}, "bank": {}, "empty": {}}, target.kv)

	target.SetSnapshotHeader(1, want.Hash, stamp)
	require.NoError(t, restore(target, want.Hash))
	require.NoError(t, target.FinishRestore())
	require.EqualValues(t, 2, target.ReplayBaseHeight())
	target = load(t, db, "acc", "bank", "empty")
	info, err := target.GetCommitInfo(1)
	require.NoError(t, err)
	require.Equal(t, stamp, info.Timestamp)
	require.Equal(t, want, target.LastCommitID())
	requireState(t, state{"acc": {"a": "1"}, "bank": {"a": "1"}, "empty": {}}, target.kv)

	// The restored node continues with the same hashes as the source.
	set(target, "bank", "a", "later")
	require.Equal(t, source.LastCommitID(), commit(t, target))
	require.EqualValues(t, 2, target.ReplayBaseHeight())
	require.Zero(t, source.ReplayBaseHeight())
	require.Error(t, target.Snapshot(0, protoio.NewDelimitedWriter(&bytes.Buffer{})))
}

// blockingWriter stops an export at its first record until release is closed.
type blockingWriter struct {
	started, release chan struct{}
	records          int
}

func (w *blockingWriter) WriteMsg(proto.Message) error {
	if w.records++; w.records == 1 {
		close(w.started)
		<-w.release
	}
	return nil
}

// A node may stop while a snapshot is being written.
func TestCloseStopsSnapshot(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	s := load(t, db, "bank")
	for i := range 100 {
		set(s, "bank", fmt.Sprint(i), "1")
	}
	commit(t, s)

	w := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	exported := make(chan error, 1)
	go func() { exported <- s.Snapshot(1, w) }()
	<-w.started
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	require.Eventually(t, s.readers.isClosed, 10*time.Second, time.Millisecond)
	select {
	case <-closed:
		t.Fatal("Close returned while the snapshot still reads")
	case <-time.After(20 * time.Millisecond):
	}
	close(w.release)
	require.NoError(t, <-closed)
	require.ErrorIs(t, <-exported, errClosed)
	require.Less(t, w.records, 5, "the export stops early")
	require.NoError(t, db.Close(), "no iterator is left open")
	require.ErrorIs(t, s.Snapshot(1, w), errClosed)
	require.Contains(t, s.Query(abci.RequestQuery{Path: "/bank/key", Data: []byte("1")}).Log, "closed")
}
