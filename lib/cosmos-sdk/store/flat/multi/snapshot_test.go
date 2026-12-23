package multi

import (
	"bytes"
	"testing"

	"github.com/cockroachdb/pebble"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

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

	// The process stops before the extensions are restored.
	require.NoError(t, restore(target, want.Hash))
	require.Equal(t, want, target.LastCommitID())
	target = load(t, db, "acc", "bank", "empty")
	require.Zero(t, target.LatestVersion(), "unfinished state must not load")
	requireState(t, state{"acc": {}, "bank": {}, "empty": {}}, target.kv)

	require.NoError(t, restore(target, want.Hash))
	require.NoError(t, target.FinishRestore())
	target = load(t, db, "acc", "bank", "empty")
	require.Equal(t, want, target.LastCommitID())
	requireState(t, state{"acc": {"a": "1"}, "bank": {"a": "1"}, "empty": {}}, target.kv)

	// The restored node continues with the same hashes as the source.
	set(target, "bank", "a", "later")
	require.Equal(t, source.LastCommitID(), commit(t, target))
	require.Error(t, target.Snapshot(0, protoio.NewDelimitedWriter(&bytes.Buffer{})))
}

// TestNoSnapshotAtTheImport checks that an imported store serves no snapshot
// from the import height, before and after its first commit.
func TestNoSnapshotAtTheImport(t *testing.T) {
	db := newDB(t)
	importIAVL(t, db)
	_, err := Adopt(db, 3, blockTime(3))
	require.NoError(t, err)
	s := load(t, db, "bank", "empty")
	refused := func() {
		t.Helper()
		var stream bytes.Buffer
		require.ErrorContains(t, s.Snapshot(3, protoio.NewDelimitedWriter(&stream)), "imported at 3")
		require.Zero(t, stream.Len())
	}
	refused()
	set(s, "bank", "a", "4")
	commit(t, s)
	refused()
	require.NoError(t, s.Snapshot(4, protoio.NewDelimitedWriter(&bytes.Buffer{})))
}
