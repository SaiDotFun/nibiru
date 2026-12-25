package snapshots_test

import (
	"math/rand"
	"os"
	"sync/atomic"
	"testing"
	"time"

	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	db "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
)

// longSnapshotter writes items until a write fails.
type longSnapshotter struct {
	mockSnapshotter
	readyAfter int
	ready      chan struct{} // closed after readyAfter items
	reading    atomic.Bool
}

func (m *longSnapshotter) Snapshot(_ uint64, w protoio.Writer) error {
	m.reading.Store(true)
	defer m.reading.Store(false)
	item := make([]byte, 1<<20)
	_, _ = rand.New(rand.NewSource(1)).Read(item)
	for i := 1; ; i++ {
		if err := snapshottypes.WriteExtensionPayload(w, item); err != nil {
			return err
		}
		if i == m.readyAfter {
			close(m.ready)
		}
	}
}

func TestManager_CloseCancelsSnapshot(t *testing.T) {
	for name, items := range map[string]int{"before the first chunk": 1, "after the first chunk": 12} {
		t.Run(name, func(t *testing.T) {
			metadata, dir := db.NewMemDB(), t.TempDir()
			store, err := snapshots.NewStore(metadata, dir)
			require.NoError(t, err)
			source := &longSnapshotter{
				mockSnapshotter: mockSnapshotter{prunedHeights: map[int64]struct{}{}},
				readyAfter:      items, ready: make(chan struct{}),
			}
			options := snapshottypes.NewSnapshotOptions(1, 2)
			manager := snapshots.NewManager(store, options, source, nil, log.NewNopLogger())

			go manager.SnapshotIfApplicable(5)
			<-source.ready
			closed := make(chan struct{})
			go func() { manager.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(30 * time.Second):
				t.Fatal("Close did not return")
			}
			require.False(t, source.reading.Load(), "nothing reads the state after Close")
			require.Contains(t, source.prunedHeights, int64(5), "the height is released for pruning")
			manager.Close() // a second call is fine

			manager.SnapshotIfApplicable(6)
			require.NotContains(t, source.prunedHeights, int64(6), "no snapshot starts after Close")

			// After a restart, the canceled snapshot is gone and a new one works.
			store, err = snapshots.NewStore(metadata, dir)
			require.NoError(t, err)
			manager = snapshots.NewManager(store, options,
				&mockSnapshotter{items: [][]byte{{1}}, prunedHeights: map[int64]struct{}{}}, nil, log.NewNopLogger())
			list, err := manager.List()
			require.NoError(t, err)
			require.Empty(t, list)
			chunk, err := manager.LoadChunk(5, snapshottypes.CurrentFormat, 0)
			require.NoError(t, err)
			require.Nil(t, chunk)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
			manager.SnapshotIfApplicable(7)
			list, err = manager.List()
			require.NoError(t, err)
			require.Len(t, list, 1)
			require.EqualValues(t, 7, list[0].Height)
		})
	}
}
